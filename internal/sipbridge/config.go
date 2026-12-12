package sipbridge

import (
	"encoding/hex"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"

	"vocat/internal/sipbridge/endpoint"
	"vocat/internal/sipbridge/yakpush"
	"vocat/internal/store"
)

type Options struct {
	PublicInterface string
	DeviceID        string
	Endpoint        endpoint.Config
	YakPush         *yakpush.Client
	YakSMS          bool
	YakSettings     *yakpush.Settings
	SettingsStore   *store.Store
	ClientCAKeyFile string
	WebSetup        bool
}

// FromEnvironment leaves the listener off unless a LAN address is configured.
func FromEnvironment(getenv func(string) string) (*Options, error) {
	listen := strings.TrimSpace(getenv("VOCAT_SIP_LISTEN"))
	publicInterface := strings.TrimSpace(getenv("VOCAT_SIP_PUBLIC_INTERFACE"))
	if listen == "" {
		if publicInterface != "" {
			return nil, fmt.Errorf("VOCAT_SIP_PUBLIC_INTERFACE requires VOCAT_SIP_LISTEN")
		}
		return nil, nil
	}
	address, err := netip.ParseAddrPort(listen)
	if err != nil || !localIPv4(address.Addr()) || address.Port() == 0 {
		return nil, fmt.Errorf("VOCAT_SIP_LISTEN must be a private IPv4 address and port")
	}
	tlsSettings, err := sipTLSFromEnvironment(getenv)
	if err != nil {
		return nil, err
	}
	if publicInterface != "" && (!publicInterfaceName.MatchString(publicInterface) || tlsSettings == nil || tlsSettings.ServerName == "") {
		return nil, fmt.Errorf("VOCAT_SIP_PUBLIC_INTERFACE requires an interface name, mTLS and a TLS hostname")
	}
	lan, err := netip.ParsePrefix(strings.TrimSpace(getenv("VOCAT_SIP_LAN")))
	if err != nil || !privatePrefix(lan) || !lan.Contains(address.Addr()) {
		return nil, fmt.Errorf("VOCAT_SIP_LAN must be a private IPv4 subnet containing VOCAT_SIP_LISTEN")
	}
	extension := strings.TrimSpace(getenv("VOCAT_SIP_EXTENSION"))
	if !validExtension(extension) {
		return nil, fmt.Errorf("VOCAT_SIP_EXTENSION must contain 1 to 16 decimal digits")
	}
	device := strings.TrimSpace(getenv("VOCAT_SIP_DEVICE"))
	if device == "" {
		return nil, fmt.Errorf("VOCAT_SIP_DEVICE must name an existing VoCat device ID")
	}
	password := getenv("VOCAT_SIP_PASSWORD")
	ha1 := getenv("VOCAT_SIP_HA1")
	if (password == "") == (ha1 == "") {
		return nil, fmt.Errorf("configure exactly one of VOCAT_SIP_HA1 and VOCAT_SIP_PASSWORD")
	}
	if ha1 != "" {
		verifier, err := hex.DecodeString(ha1)
		if err != nil || len(verifier) != 16 {
			return nil, fmt.Errorf("VOCAT_SIP_HA1 must be a 32-character hexadecimal verifier")
		}
	} else if !validPassword(password) {
		return nil, fmt.Errorf("VOCAT_SIP_PASSWORD must be 16 to 256 bytes without line breaks")
	}
	push, sms, err := yakPushFromEnvironment(getenv)
	if err != nil {
		return nil, err
	}
	settings, err := yakSettingsFromEnvironment(getenv, push)
	if err != nil {
		return nil, err
	}
	return &Options{
		PublicInterface: publicInterface,
		ClientCAKeyFile: strings.TrimSpace(getenv("VOCAT_SIP_TLS_CLIENT_CA_KEY_FILE")),
		DeviceID:        device,
		YakPush:         push,
		YakSMS:          sms,
		YakSettings:     settings,
		Endpoint: endpoint.Config{
			Listen: address, Allowed: lan.Masked(), Extension: extension, Password: password, DigestHA1: ha1,
			TLS: tlsSettings,
		},
	}, nil
}

func validPassword(password string) bool {
	return len(password) >= 16 && len(password) <= 256 && !strings.ContainsAny(password, "\r\n\x00")
}

func validExtension(extension string) bool {
	return len(extension) > 0 && len(extension) <= 16 && strings.Trim(extension, "0123456789") == ""
}

func yakSettingsFromEnvironment(getenv func(string) string, push *yakpush.Client) (*yakpush.Settings, error) {
	directory := strings.TrimSpace(getenv("VOCAT_YAK_PUSH_SETTINGS_DIR"))
	if directory == "" {
		return nil, nil
	}
	if !push.SupportsMessage() {
		return nil, fmt.Errorf("VOCAT_YAK_PUSH_SETTINGS_DIR requires a self-hosted Yak push service")
	}
	var proxyIP netip.Addr
	if value := strings.TrimSpace(getenv("VOCAT_YAK_PUSH_HTTPS_PROXY_IP")); value != "" {
		var err error
		proxyIP, err = netip.ParseAddr(value)
		if err != nil || (!proxyIP.IsLoopback() && !proxyIP.IsPrivate()) {
			return nil, fmt.Errorf("VOCAT_YAK_PUSH_HTTPS_PROXY_IP must be a single local IP address")
		}
	}
	settings, err := yakpush.OpenSettings(directory, proxyIP)
	if err != nil {
		return nil, err
	}
	origin := strings.TrimSpace(getenv("VOCAT_YAK_CALLBACK_ORIGIN"))
	if origin != "" || getenv("VOCAT_YAK_PUSH_RECEIVERS") == "1" {
		if err := settings.EnableReceivers(origin); err != nil {
			return nil, err
		}
	}
	return settings, nil
}

func yakPushFromEnvironment(getenv func(string) string) (*yakpush.Client, bool, error) {
	baseURL := strings.TrimSpace(getenv("VOCAT_YAK_PUSH_URL"))
	keyFile := strings.TrimSpace(getenv("VOCAT_YAK_PUSH_API_KEY_FILE"))
	token := getenv("VOCAT_YAK_PUSH_TOKEN")
	smsEnabled := false
	if value := strings.TrimSpace(getenv("VOCAT_YAK_SMS_ENABLED")); value != "" {
		var err error
		smsEnabled, err = strconv.ParseBool(value)
		if err != nil {
			return nil, false, fmt.Errorf("VOCAT_YAK_SMS_ENABLED must be a boolean")
		}
	}
	if baseURL != "" || keyFile != "" {
		if baseURL == "" || keyFile == "" || token != "" {
			return nil, false, fmt.Errorf("self-hosted Yak push requires a URL and API key file, with the legacy token unset")
		}
		key, err := os.ReadFile(keyFile)
		if err != nil {
			return nil, false, fmt.Errorf("could not read the Yak push API key file: %w", err)
		}
		push, err := yakpush.NewSelfHosted(baseURL, strings.TrimSpace(string(key)))
		return push, smsEnabled, err
	}
	if smsEnabled {
		return nil, false, fmt.Errorf("VOCAT_YAK_SMS_ENABLED requires a self-hosted Yak push service")
	}
	if token == "" {
		return nil, false, nil
	}
	push, err := yakpush.New(token)
	return push, false, err
}

func sipTLSFromEnvironment(getenv func(string) string) (*endpoint.TLSConfig, error) {
	transport := strings.ToLower(strings.TrimSpace(getenv("VOCAT_SIP_TRANSPORT")))
	settings := endpoint.TLSConfig{
		CertFile:     strings.TrimSpace(getenv("VOCAT_SIP_TLS_CERT_FILE")),
		KeyFile:      strings.TrimSpace(getenv("VOCAT_SIP_TLS_KEY_FILE")),
		ClientCAFile: strings.TrimSpace(getenv("VOCAT_SIP_TLS_CLIENT_CA_FILE")),
		ServerName:   strings.TrimSpace(getenv("VOCAT_SIP_TLS_SERVER_NAME")),
	}
	hasTLSSettings := settings != (endpoint.TLSConfig{})
	switch transport {
	case "":
		if !hasTLSSettings {
			return nil, nil
		}
	case "tls":
	case "udp":
		if hasTLSSettings {
			return nil, fmt.Errorf("SIP TLS settings cannot be used with VOCAT_SIP_TRANSPORT=udp")
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("VOCAT_SIP_TRANSPORT must be tls or udp")
	}
	if settings.CertFile == "" || settings.KeyFile == "" || settings.ClientCAFile == "" {
		return nil, fmt.Errorf("SIP TLS requires VOCAT_SIP_TLS_CERT_FILE, VOCAT_SIP_TLS_KEY_FILE, and VOCAT_SIP_TLS_CLIENT_CA_FILE")
	}
	return &settings, nil
}

func localIPv4(ip netip.Addr) bool {
	return ip.Is4() && (ip.IsPrivate() || ip.IsLoopback())
}

func privatePrefix(prefix netip.Prefix) bool {
	for _, private := range []netip.Prefix{
		netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 0, 0, 0}), 8),
		netip.PrefixFrom(netip.AddrFrom4([4]byte{172, 16, 0, 0}), 12),
		netip.PrefixFrom(netip.AddrFrom4([4]byte{192, 168, 0, 0}), 16),
		netip.PrefixFrom(netip.AddrFrom4([4]byte{127, 0, 0, 0}), 8),
	} {
		if prefix.Bits() >= private.Bits() && private.Contains(prefix.Masked().Addr()) {
			return true
		}
	}
	return false
}

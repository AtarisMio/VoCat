// Package cellularpcm provides 8 kHz, 16-bit mono audio for a Quectel USB modem.
package cellularpcm

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

const (
	alsaCapture  = "/usr/bin/arecord"
	alsaPlayback = "/usr/bin/aplay"
)

var (
	cardNamePattern   = regexp.MustCompile(`^card([0-9]+)$`)
	pcmCapturePattern = regexp.MustCompile(`^pcmC([0-9]+)D([0-9]+)c$`)
	alsaDevicePattern = regexp.MustCompile(`^hw:(?:CARD=)?([A-Za-z0-9_]+),(?:DEV=)?([0-9]+)$`)
)

// Device is a full-duplex ALSA endpoint verified to belong to the selected USB modem.
type Device struct {
	usbPath    string
	generation string
	card       int
	pcm        int
}

// Resolve finds the modem's UAC endpoint in the current Linux USB topology.
func Resolve(modemUSBPath, choice string) (Device, error) {
	if runtime.GOOS != "linux" {
		return Device{}, errors.New("USB modem audio requires Linux ALSA")
	}
	for _, executable := range []string{alsaCapture, alsaPlayback} {
		info, err := os.Stat(executable)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			return Device{}, errors.New("ALSA capture and playback tools are unavailable")
		}
	}
	return findDevice("/sys", "/dev", modemUSBPath, choice)
}

// Validate rechecks device ownership and the modem's USB enumeration generation.
func (device Device) Validate() error {
	current, err := findDevice("/sys", "/dev", device.usbPath, device.alsaAddress())
	if err != nil || current != device {
		return errors.New("the USB audio device changed during the call")
	}
	return nil
}

func (device Device) alsaAddress() string {
	return fmt.Sprintf("hw:%d,%d", device.card, device.pcm)
}

func findDevice(sysRoot, devRoot, modemUSBPath, choice string) (Device, error) {
	devices, err := filepath.EvalSymlinks(filepath.Join(sysRoot, "devices"))
	if err != nil {
		return Device{}, errors.New("Linux USB sysfs devices are unavailable")
	}
	devicePath, err := filepath.EvalSymlinks(modemUSBPath)
	if err != nil || !inside(devices, devicePath) {
		return Device{}, errors.New("the modem has no verified USB sysfs identity")
	}
	if attr(devicePath, "idVendor") != "2c7c" || attr(devicePath, "idProduct") != "0125" {
		return Device{}, errors.New("the USB modem does not have a supported UAC configuration")
	}
	bus, address := attr(devicePath, "busnum"), attr(devicePath, "devnum")
	if bus == "" || address == "" {
		return Device{}, errors.New("the modem USB enumeration cannot be verified")
	}
	cardChoice, pcmChoice := "", ""
	if choice = strings.TrimSpace(choice); choice != "" {
		match := alsaDevicePattern.FindStringSubmatch(choice)
		if match == nil {
			return Device{}, errors.New("audio_device must name a verified ALSA hw endpoint")
		}
		cardChoice, pcmChoice = match[1], match[2]
	}

	sound := filepath.Join(sysRoot, "class", "sound")
	entries, err := os.ReadDir(sound)
	if err != nil {
		return Device{}, errors.New("Linux ALSA audio devices are unavailable")
	}
	var selected Device
	for _, cardEntry := range entries {
		cardMatch := cardNamePattern.FindStringSubmatch(cardEntry.Name())
		if cardMatch == nil {
			continue
		}
		card := cardMatch[1]
		cardPath, err := filepath.EvalSymlinks(filepath.Join(sound, cardEntry.Name()))
		if err != nil {
			continue
		}
		if cardChoice != "" && cardChoice != card && cardChoice != attr(cardPath, "id") {
			continue
		}
		audioInterface, err := filepath.EvalSymlinks(filepath.Join(cardPath, "device"))
		if err != nil || filepath.Dir(audioInterface) != devicePath || !inside(audioInterface, cardPath) ||
			attr(audioInterface, "bInterfaceClass") != "01" {
			continue
		}
		if !hasSoundNode(sound, devRoot, cardPath, "controlC"+card) {
			continue
		}
		for _, pcmEntry := range entries {
			match := pcmCapturePattern.FindStringSubmatch(pcmEntry.Name())
			if match == nil || match[1] != card || (pcmChoice != "" && pcmChoice != match[2]) {
				continue
			}
			capture := pcmEntry.Name()
			playback := strings.TrimSuffix(capture, "c") + "p"
			if !hasSoundNode(sound, devRoot, cardPath, capture) || !hasSoundNode(sound, devRoot, cardPath, playback) {
				continue
			}
			if selected.usbPath != "" {
				return Device{}, errors.New("multiple modem ALSA paths match; select an explicit audio_device")
			}
			cardNumber, cardErr := strconv.Atoi(card)
			pcmNumber, pcmErr := strconv.Atoi(match[2])
			if cardErr != nil || pcmErr != nil {
				continue
			}
			selected = Device{usbPath: devicePath, generation: bus + ":" + address, card: cardNumber, pcm: pcmNumber}
		}
	}
	if selected.usbPath == "" {
		return Device{}, errors.New("the modem has no matching full-duplex ALSA audio endpoint")
	}
	return selected, nil
}

func hasSoundNode(sound, devRoot, card, name string) bool {
	path, err := filepath.EvalSymlinks(filepath.Join(sound, name))
	if err != nil || !inside(card, path) {
		return false
	}
	info, err := os.Stat(filepath.Join(devRoot, "snd", name))
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func inside(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != "." && relative != ".." && !strings.HasPrefix(relative, ".."+string(os.PathSeparator))
}

func attr(root, name string) string {
	data, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

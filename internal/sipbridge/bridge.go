package sipbridge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"vocat/internal/sipbridge/endpoint"
	"vocat/internal/sipbridge/media"
	"vocat/internal/sipbridge/yakpush"
	"vocat/internal/vowifi"
)

const (
	ringTimeout           = 45 * time.Second
	pollInterval          = 200 * time.Millisecond
	mediaTimeout          = 5 * time.Second
	hangupTimeout         = 4 * time.Second
	handsetRTPIdleTimeout = 2 * time.Minute
)

type IMSCalls interface {
	Calls(deviceID string) ([]vowifi.Call, error)
	AnswerCall(ctx context.Context, deviceID, callID string) (vowifi.Call, error)
	HangupCall(ctx context.Context, deviceID, callID string) error
	CallMedia(ctx context.Context, deviceID, callID string) (vowifi.CallMedia, error)
}

// CellularCall identifies a single native voice call and its PCM stream.
type CellularCall interface {
	State(context.Context) (string, error)
	Answer(context.Context) error
	Hangup(context.Context) error
	CallMedia(context.Context) (vowifi.CallMedia, error)
	Close() error
}

type audio interface {
	ReadPCM(context.Context) ([]int16, error)
	WritePCM([]int16) error
}

type phoneLeg interface {
	audio
	Done() <-chan struct{}
	Close() error
}

type Bridge struct {
	ctx          context.Context
	deviceID     string
	ims          IMSCalls
	dial         func(context.Context, string, string) (phoneLeg, error)
	dialCellular CellularDialer
	logger       *slog.Logger
	push         *yakpush.Client
	pushSettings *yakpush.Settings

	mu       sync.Mutex
	listener *listenerSettings
	busy     bool
	claims   map[mediaKey]struct{}
	test     *activeTestCall
}

type mediaKey struct {
	deviceID string
	callID   string
}

func Start(ctx context.Context, options Options, ims IMSCalls, logger *slog.Logger) (*Bridge, error) {
	if logger == nil {
		logger = slog.Default()
	}
	local := options.Endpoint.Listen.Addr()
	pushHost := local.String()
	if options.Endpoint.TLS != nil && options.Endpoint.TLS.ServerName != "" {
		pushHost = options.Endpoint.TLS.ServerName
	}
	b := &Bridge{
		ctx: ctx, deviceID: options.DeviceID, ims: ims, logger: logger,
		push: options.YakPush, pushSettings: options.YakSettings,
	}
	if err := b.startListener(options); err != nil {
		return nil, err
	}
	b.dial = func(ctx context.Context, extension, caller string) (phoneLeg, error) {
		// queue and TestCall reserve the listener for the entire call.
		return dialExtension(ctx, b.listener.service, extension, b.listener.mediaRoute(), caller, pushHost, b.push, b.pushSettings, logger)
	}
	return b, nil
}

// Incoming queues ringing without blocking the carrier's SIP receive loop.
func (b *Bridge) Incoming(deviceID, callID, caller string) {
	if b == nil || callID == "" {
		return
	}
	b.queue(deviceID, func(ext string) { b.deliver(b.ctx, deviceID, ext, callID, caller) })
}

// IncomingCellular gives the bridge ownership of the call handle. A browser
// can still answer first; the handle must then stop ringing the extension.
func (b *Bridge) IncomingCellular(deviceID, callID, caller string, call CellularCall) {
	if call == nil {
		return
	}
	if b == nil || callID == "" || !b.queue(deviceID, func(ext string) {
		defer call.Close()
		b.deliverCarrier(b.ctx, deviceID, ext, callID, caller, call)
	}) {
		_ = call.Close()
	}
}

func (b *Bridge) queue(deviceID string, deliver func(string)) bool {
	b.mu.Lock()
	extension := b.extensionLocked(deviceID)
	if b.busy || (b.listener == nil && b.deviceID != deviceID) || (b.listener != nil && (extension == "" || !b.listener.running())) {
		b.mu.Unlock()
		return false
	}
	b.busy = true
	test := b.test
	b.mu.Unlock()
	if test != nil {
		test.cancel(ErrTestCallBusy)
	}
	go func() {
		defer func() {
			b.mu.Lock()
			b.busy = false
			b.mu.Unlock()
		}()
		if test != nil {
			// Give the test's CANCEL or BYE a head start before dialing the
			// same handset for the real call.
			<-test.done
		}
		deliver(extension)
	}()
	return true
}

// ClaimMedia prevents the browser and extension from consuming the same PCM queue.
func (b *Bridge) ClaimMedia(deviceID, callID string) (func(), bool) {
	if b == nil {
		return func() {}, true
	}
	key := mediaKey{deviceID, callID}
	b.mu.Lock()
	defer b.mu.Unlock()
	if (b.listener == nil && b.deviceID != "" && b.deviceID != deviceID) || (b.listener != nil && b.extensionLocked(deviceID) == "") {
		return func() {}, true
	}
	if _, exists := b.claims[key]; exists {
		return nil, false
	}
	if b.claims == nil {
		b.claims = make(map[mediaKey]struct{})
	}
	b.claims[key] = struct{}{}
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.claims, key)
			b.mu.Unlock()
		})
	}, true
}

func (b *Bridge) deliver(ctx context.Context, deviceID, extension, callID, caller string) {
	incoming := b.call(deviceID, callID)
	if incoming.State != "ringing" {
		return
	}
	if incoming.Codec != "" && incoming.Codec != "PCMA" && incoming.Codec != "PCMU" {
		b.logger.Info("SIP extension skipped call without compatible IMS audio", "codec", incoming.Codec)
		return
	}
	b.deliverCarrier(ctx, deviceID, extension, callID, caller, imsCall{bridge: b, deviceID: deviceID, id: callID})
}

func (b *Bridge) deliverCarrier(ctx context.Context, deviceID, extension, callID, caller string, carrier CellularCall) {
	state, err := carrier.State(ctx)
	if err != nil || state != "ringing" {
		return
	}
	ringCtx, stopRinging := watchCall(ctx, carrier, "ringing", ringTimeout)
	phone, err := b.dial(ringCtx, extension, caller)
	stopRinging()
	if err != nil {
		if errors.Is(err, endpoint.ErrDeclined) {
			hangupCarrier(carrier, "ringing")
		} else if !errors.Is(err, context.Canceled) && !errors.Is(err, errUnregistered) {
			b.logger.Debug("SIP extension did not connect")
		}
		return
	}
	defer phone.Close()

	release, ok := b.ClaimMedia(deviceID, callID)
	if !ok {
		return
	}
	defer release()
	if ctx.Err() != nil || channelClosed(phone.Done()) {
		return
	}

	answerCtx, stopAnswer := context.WithTimeout(ctx, mediaTimeout)
	go cancelWhenPhoneEnds(answerCtx, stopAnswer, phone.Done())
	err = carrier.Answer(answerCtx)
	stopAnswer()
	if err != nil {
		return
	}
	// From here on, the extension owns this carrier call. Timeout or endpoint
	// hangup must release it, including failure to negotiate audio.
	defer hangupAnsweredCarrier(carrier)

	audioCtx, stopAudio := watchCall(ctx, carrier, "active", 0)
	defer stopAudio()
	go cancelWhenPhoneEnds(audioCtx, stopAudio, phone.Done())
	mediaCtx, stopMedia := context.WithTimeout(audioCtx, mediaTimeout)
	stream, err := carrier.CallMedia(mediaCtx)
	stopMedia()
	if err != nil {
		b.logger.Warn("SIP extension could not open carrier audio", "error", err)
		return
	}
	b.logger.Debug("SIP extension PCM bridge connected", "codec", stream.Codec())
	relayAudio(audioCtx, phone, stream)
}

type imsCall struct {
	deviceID string
	bridge   *Bridge
	id       string
}

func (c imsCall) State(context.Context) (string, error) {
	return c.bridge.call(c.deviceID, c.id).State, nil
}

func (c imsCall) Answer(ctx context.Context) error {
	if c.bridge.call(c.deviceID, c.id).State != "ringing" {
		return errors.New("IMS call is no longer ringing")
	}
	_, err := c.bridge.ims.AnswerCall(ctx, c.deviceID, c.id)
	return err
}

func (c imsCall) Hangup(ctx context.Context) error {
	state := c.bridge.call(c.deviceID, c.id).State
	if state != "active" && state != "ringing" {
		return nil
	}
	return c.bridge.ims.HangupCall(ctx, c.deviceID, c.id)
}

func (c imsCall) CallMedia(ctx context.Context) (vowifi.CallMedia, error) {
	stream, err := c.bridge.waitMedia(ctx, c.deviceID, c.id)
	if err != nil {
		return nil, err
	}
	return g711Audio{stream}, nil
}

func (imsCall) Close() error { return nil }

func (b *Bridge) call(deviceID, callID string) vowifi.Call {
	if b.ims == nil {
		return vowifi.Call{}
	}
	calls, err := b.ims.Calls(deviceID)
	if err == nil {
		for _, call := range calls {
			if call.ID == callID && call.Direction == "incoming" {
				return call
			}
		}
	}
	return vowifi.Call{}
}

func watchCall(ctx context.Context, call CellularCall, expected string, timeout time.Duration) (context.Context, context.CancelFunc) {
	var watch context.Context
	var cancel context.CancelFunc
	if timeout > 0 {
		watch, cancel = context.WithTimeout(ctx, timeout)
	} else {
		watch, cancel = context.WithCancel(ctx)
	}
	go func() {
		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-watch.Done():
				return
			case <-ticker.C:
				if state, err := call.State(watch); err != nil || state != expected {
					cancel()
					return
				}
			}
		}
	}()
	return watch, cancel
}

func (b *Bridge) waitMedia(ctx context.Context, deviceID, callID string) (vowifi.CallMedia, error) {
	ctx, cancel := context.WithTimeout(ctx, mediaTimeout)
	defer cancel()
	ticker := time.NewTicker(80 * time.Millisecond)
	defer ticker.Stop()
	for {
		carrier, err := b.ims.CallMedia(ctx, deviceID, callID)
		if err == nil {
			switch carrier.Codec() {
			case "PCMA", "PCMU":
				return carrier, nil
			default:
				return nil, errors.New("the carrier offer did not negotiate G.711")
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func hangupCarrier(call CellularCall, expected string) {
	ctx, cancel := context.WithTimeout(context.Background(), hangupTimeout)
	defer cancel()
	if state, err := call.State(ctx); err == nil && state == expected {
		_ = call.Hangup(ctx)
	}
}

func hangupAnsweredCarrier(call CellularCall) {
	ctx, cancel := context.WithTimeout(context.Background(), hangupTimeout)
	defer cancel()
	_ = call.Hangup(ctx)
}

type g711Audio struct{ vowifi.CallMedia }

func (carrier g711Audio) ReadPCM(ctx context.Context) ([]int16, error) {
	samples, err := carrier.CallMedia.ReadPCM(ctx)
	if err != nil {
		return nil, err
	}
	if err := carrier.checkCodec(); err != nil {
		return nil, err
	}
	return samples, nil
}

func (carrier g711Audio) WritePCM(samples []int16) error {
	if err := carrier.checkCodec(); err != nil {
		return err
	}
	return carrier.CallMedia.WritePCM(samples)
}

func (carrier g711Audio) checkCodec() error {
	switch carrier.Codec() {
	case "PCMA", "PCMU":
		return nil
	default:
		return errors.New("IMS changed to a codec not supported by the SIP bridge")
	}
}

func relayAudio(ctx context.Context, phone, carrier audio) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var done sync.WaitGroup
	transfer := func(input, output audio) {
		defer done.Done()
		defer cancel()
		for ctx.Err() == nil {
			samples, err := input.ReadPCM(ctx)
			if err != nil || output.WritePCM(samples) != nil {
				return
			}
		}
	}
	done.Add(2)
	go transfer(phone, carrier)
	go transfer(carrier, phone)
	done.Wait()
}

func channelClosed(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func cancelWhenPhoneEnds(ctx context.Context, cancel context.CancelFunc, done <-chan struct{}) {
	select {
	case <-ctx.Done():
	case <-done:
		cancel()
	}
}

var errUnregistered = errors.New("SIP extension not registered")

type handsetAudio struct{ *media.Session }

type sipPhone struct {
	handsetAudio
	dialog *endpoint.Dialog
}

func dialExtension(ctx context.Context, service *endpoint.Endpoint, extension string, route mediaRoute, caller, pushHost string, push *yakpush.Client, settings *yakpush.Settings, logger *slog.Logger) (phoneLeg, error) {
	if settings != nil && !settings.CanWake(extension) {
		push = nil
	}
	if push != nil {
		go func() {
			var identifier [16]byte
			if _, err := rand.Read(identifier[:]); err != nil {
				logger.Warn("could not generate a Yak call notification ID", "error", err)
				return
			}
			uri, id := pushURI(caller, pushHost), hex.EncodeToString(identifier[:])
			var err error
			if settings != nil {
				err = settings.NotifyCall(ctx, push, extension, uri, id)
			} else {
				err = push.NotifyCall(ctx, uri, id)
			}
			if err != nil && ctx.Err() == nil {
				logger.Warn("Yak Phone wake request failed", "error", err)
			}
		}()
	}

	return ringHandsets(ctx, service, extension, route, caller, push != nil)
}

// ringHandsets follows live registrations while the carrier is ringing. Each
// authenticated flow gets its own INVITE, SDP keys, dialog and cancellation.
// Only the first usable answer transfers ownership to the carrier bridge.
func ringHandsets(ctx context.Context, service *endpoint.Endpoint, extension string, route mediaRoute, caller string, waking bool) (phoneLeg, error) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	type branch struct {
		cancel context.CancelFunc
		failed error
	}
	type result struct {
		binding endpoint.Binding
		phone   phoneLeg
		err     error
	}
	// A ready leg can only be handed to a live receiver. If another answer
	// wins, the worker closes its own dialog, even for simultaneous 200s.
	answers := make(chan result)
	attempts := make(map[endpoint.Binding]*branch)
	route.deferPublicBind = true
	// A registered phone may decline before another wakes via PushKit.
	const wakeGrace = 4 * time.Second
	graceUntil := time.Now().Add(wakeGrace)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		live := service.LookupExtensions(extension)
		for binding, attempt := range attempts {
			if !slices.Contains(live, binding) {
				attempt.cancel()
				delete(attempts, binding)
			}
		}
		var failure error
		var pending bool
		for _, binding := range live {
			if previous := attempts[binding]; previous != nil {
				if previous.failed == nil {
					pending = true
				} else if failure == nil || !errors.Is(previous.failed, endpoint.ErrDeclined) {
					failure = previous.failed
				}
				continue
			}
			pending = true
			leg, cancel := context.WithCancel(ctx)
			attempts[binding] = &branch{cancel: cancel}
			go func() {
				phone, err := dialBinding(leg, service, binding, route, caller)
				select {
				case answers <- result{binding, phone, err}:
				case <-leg.Done():
					if phone != nil {
						_ = phone.Close()
					}
				}
			}()
		}
		if !pending {
			if failure != nil && (!waking || !time.Now().Before(graceUntil)) {
				return nil, failure
			}
			if !waking {
				return nil, errUnregistered
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-service.Done():
			return nil, errUnregistered
		case <-ticker.C:
		case answer := <-answers:
			attempt := attempts[answer.binding]
			if attempt != nil {
				attempt.cancel()
				attempt.failed = answer.err
			}
			if answer.phone != nil {
				if attempt != nil && ctx.Err() == nil && slices.Contains(service.LookupExtensions(extension), answer.binding) && !channelClosed(answer.phone.Done()) {
					return answer.phone, nil
				}
				go answer.phone.Close()
				if attempt != nil {
					attempt.failed = errUnregistered
				}
			}
		}
	}
}

func pushURI(sender, host string) string {
	return "sip:" + sipSender(sender) + "@" + host
}

func sipSender(sender string) string {
	if sender == "" || len(sender) > 64 || strings.ContainsFunc(sender, func(r rune) bool {
		return !((r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || strings.ContainsRune("+._~-", r))
	}) {
		sender = "anonymous"
	}
	return sender
}

func dialBinding(ctx context.Context, service *endpoint.Endpoint, binding endpoint.Binding, route mediaRoute, caller string) (phoneLeg, error) {
	rtpSession, err := route.open(binding.IP)
	if err != nil {
		return nil, err
	}
	dialog, err := service.Dial(ctx, binding, caller, rtpSession.Offer())
	if err != nil {
		_ = rtpSession.Close()
		return nil, err
	}
	phone := &sipPhone{handsetAudio: handsetAudio{rtpSession}, dialog: dialog}
	if err := rtpSession.Accept(dialog.SDP); err != nil {
		_ = phone.Close()
		return nil, err
	}
	return phone, nil
}

func (p *sipPhone) Done() <-chan struct{} { return p.dialog.Done() }

func (p handsetAudio) ReadPCM(ctx context.Context) ([]int16, error) {
	ctx, cancel := context.WithTimeout(ctx, handsetRTPIdleTimeout)
	defer cancel()
	return p.Session.ReadPCM(ctx)
}

func (p *sipPhone) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), hangupTimeout)
	defer cancel()
	return errors.Join(p.Session.Close(), p.dialog.Hangup(ctx))
}

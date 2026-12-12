package server

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/coder/websocket"

	"vocat/internal/cellularpcm"
	"vocat/internal/store"
	"vocat/internal/vowifi"
)

const maxCallMediaMessage = 16 << 10

// handleCallMedia upgrades an authenticated same-origin request to a binary
// PCM bridge. Each WebSocket message contains little-endian signed 16-bit,
// 8 kHz, mono samples. Native outgoing calls can receive early audio before
// answer, but the modem must confirm the call is active before any uplink.
func (s *Server) handleCallMedia(w http.ResponseWriter, r *http.Request, config store.Device) bool {
	if !requireMethod(w, r, http.MethodGet) {
		return true
	}
	isNative := s.callTransport(config.ID) == "cellular"
	logMedia := func(stage string, frames int) {
		if isNative && s.logger != nil {
			s.logger.Info("cellular browser audio", "category", "call", "event", "call.cellular_media",
				"device_id", config.ID, "stage", stage, "downlink_frames", frames)
		}
	}
	callID := strings.TrimSpace(r.URL.Query().Get("call_id"))
	if callID == "" || len(callID) > 256 {
		logMedia("invalid_request", 0)
		writeError(w, http.StatusBadRequest, "invalid_call_id", "call_id is required")
		return true
	}
	var media vowifi.CallMedia
	var native *cellularMediaBinding
	var err error
	if isNative {
		if !cellularMediaOwner.TryLock() {
			logMedia("busy", 0)
			writeError(w, http.StatusConflict, "call_media_in_use", "call audio is already connected")
			return true
		}
		defer cellularMediaOwner.Unlock()
		native, err = s.cellularMediaBinding(r.Context(), config, callID)
	} else {
		controller, ok := s.vowifi.(VoWiFiCallMediaController)
		if !ok {
			writeError(w, http.StatusNotImplemented, "call_media_unavailable", "the active IMS session does not expose RTP media")
			return true
		}
		if s.claimCallMedia != nil {
			release, ok := s.claimCallMedia(config.ID, callID)
			if !ok {
				writeError(w, http.StatusConflict, "call_media_in_use", "call audio is already connected")
				return true
			}
			defer release()
		}
		media, err = controller.CallMedia(r.Context(), config.ID, callID)
	}
	if err != nil {
		logMedia("binding_failed", 0)
		writeError(w, http.StatusConflict, "call_media_unavailable", err.Error())
		return true
	}
	connection, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		logMedia("websocket_failed", 0)
		return true
	}
	connection.SetReadLimit(maxCallMediaMessage)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer connection.Close(websocket.StatusNormalClosure, "call media closed")
	if isNative {
		if !s.cellularMediaStillMatches(ctx, native) {
			logMedia("identity_changed", 0)
			_ = connection.Close(websocket.StatusPolicyViolation, "native voice call changed")
			return true
		}
		audio, err := cellularpcm.Open(ctx, native.audio)
		if err != nil {
			logMedia("audio_open_failed", 0)
			_ = connection.Close(websocket.StatusInternalError, "USB modem audio unavailable")
			return true
		}
		media = audio
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			s.watchCellularMedia(ctx, cancel, native)
		}()
		defer func() {
			cancel()
			_ = audio.Close()
			<-watchDone
		}()
	}

	logMedia("opened", 0)
	go func() {
		defer cancel()
		frames, stage := sendCallDownlink(ctx, media, func(payload []byte) error {
			return connection.Write(ctx, websocket.MessageBinary, payload)
		})
		logMedia(stage, frames)
	}()

	for {
		messageType, payload, readErr := connection.Read(ctx)
		if readErr != nil {
			return true
		}
		if messageType != websocket.MessageBinary || len(payload) == 0 || len(payload)%2 != 0 {
			continue
		}
		if err := writeCallMediaPayload(media, native, payload); err != nil {
			return true
		}
	}
}

// Only the sender owns the count. A completed write does not imply playback.
func sendCallDownlink(ctx context.Context, media vowifi.CallMedia, write func([]byte) error) (int, string) {
	frames := 0
	for {
		samples, err := media.ReadPCM(ctx)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) {
				return frames, "closed"
			}
			return frames, "audio_read_failed"
		}
		payload := make([]byte, len(samples)*2)
		for index, sample := range samples {
			binary.LittleEndian.PutUint16(payload[index*2:], uint16(sample))
		}
		if err := write(payload); err != nil {
			if ctx.Err() != nil {
				return frames, "closed"
			}
			return frames, "socket_write_failed"
		}
		frames++
	}
}

func writeCallMediaPayload(media vowifi.CallMedia, native *cellularMediaBinding, payload []byte) error {
	if native != nil && !native.uplinkEnabled.Load() {
		return nil // Discard early microphone frames, never queue them for answer.
	}
	samples := make([]int16, len(payload)/2)
	for index := range samples {
		samples[index] = int16(binary.LittleEndian.Uint16(payload[index*2:]))
	}
	return media.WritePCM(samples)
}

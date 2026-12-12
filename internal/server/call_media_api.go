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
// 8 kHz, mono samples from the active IMS or USB modem voice call.
func (s *Server) handleCallMedia(w http.ResponseWriter, r *http.Request, config store.Device) bool {
	if !requireMethod(w, r, http.MethodGet) {
		return true
	}
	callID := strings.TrimSpace(r.URL.Query().Get("call_id"))
	if callID == "" || len(callID) > 256 {
		writeError(w, http.StatusBadRequest, "invalid_call_id", "call_id is required")
		return true
	}
	var media vowifi.CallMedia
	var native cellularMediaBinding
	var err error
	isNative := s.callTransport(config.ID) == "cellular"
	if isNative {
		if !cellularMediaOwner.TryLock() {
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
		writeError(w, http.StatusConflict, "call_media_unavailable", err.Error())
		return true
	}
	connection, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return true
	}
	connection.SetReadLimit(maxCallMediaMessage)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer connection.Close(websocket.StatusNormalClosure, "call media closed")
	if isNative {
		if !s.cellularMediaStillMatches(ctx, native) {
			_ = connection.Close(websocket.StatusPolicyViolation, "native voice call changed")
			return true
		}
		audio, err := cellularpcm.Open(ctx, native.audio)
		if err != nil {
			s.logger.Debug("could not open USB modem audio", "device_id", config.ID, "error", err)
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

	downlink := make(chan error, 1)
	go func() {
		defer cancel()
		for {
			samples, readErr := media.ReadPCM(ctx)
			if readErr != nil {
				downlink <- readErr
				return
			}
			payload := make([]byte, len(samples)*2)
			for index, sample := range samples {
				binary.LittleEndian.PutUint16(payload[index*2:], uint16(sample))
			}
			if writeErr := connection.Write(ctx, websocket.MessageBinary, payload); writeErr != nil {
				downlink <- writeErr
				return
			}
		}
	}()

	for {
		select {
		case err := <-downlink:
			if !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) {
				s.logger.Debug("call media downlink closed", "device_id", config.ID, "call_id", callID, "error", err)
			}
			return true
		default:
		}
		messageType, payload, readErr := connection.Read(ctx)
		if readErr != nil {
			return true
		}
		if messageType != websocket.MessageBinary || len(payload) == 0 || len(payload)%2 != 0 {
			continue
		}
		samples := make([]int16, len(payload)/2)
		for index := range samples {
			samples[index] = int16(binary.LittleEndian.Uint16(payload[index*2:]))
		}
		if err := media.WritePCM(samples); err != nil {
			return true
		}
	}
}

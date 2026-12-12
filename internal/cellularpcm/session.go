package cellularpcm

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

const frameSamples = 160

// Session owns the modem's duplex ALSA streams for a single call.
type Session struct {
	ctx     context.Context
	cancel  context.CancelFunc
	capture *os.File
	speaker *os.File
	frames  chan []int16
	run     sync.WaitGroup
	writeMu sync.Mutex
}

// Open starts the verified modem audio endpoint using exact PCM device arguments.
func Open(ctx context.Context, device Device) (*Session, error) {
	if err := device.Validate(); err != nil {
		return nil, err
	}
	session, err := openSession(ctx, device.alsaAddress(), alsaCapture, alsaPlayback)
	if err != nil {
		return nil, err
	}
	if err := device.Validate(); err != nil {
		_ = session.Close()
		return nil, err
	}
	return session, nil
}

func openSession(parent context.Context, address, recordPath, playPath string) (*Session, error) {
	capture, captureSink, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer captureSink.Close()
	playbackSource, speaker, err := os.Pipe()
	if err != nil {
		_ = capture.Close()
		return nil, err
	}
	defer playbackSource.Close()

	ctx, cancel := context.WithCancel(parent)
	args := []string{"-q", "-D", address, "-t", "raw", "-f", "S16_LE", "-r", "8000", "-c", "1",
		"--period-time=40000", "--buffer-time=120000", "-"}
	record := exec.CommandContext(ctx, recordPath, args...)
	play := exec.CommandContext(ctx, playPath, args...)
	record.Stdout = captureSink
	play.Stdin = playbackSource
	startErr := record.Start()
	if startErr == nil {
		startErr = play.Start()
		if startErr != nil {
			cancel()
			_ = record.Wait()
		}
	}
	if startErr != nil {
		cancel()
		_ = capture.Close()
		_ = speaker.Close()
		return nil, fmt.Errorf("start USB modem PCM: %w", startErr)
	}

	session := &Session{ctx: ctx, cancel: cancel, capture: capture, speaker: speaker, frames: make(chan []int16, 4)}
	session.run.Go(func() { _ = record.Wait(); cancel() })
	session.run.Go(func() { _ = play.Wait(); cancel() })
	session.run.Go(func() {
		<-ctx.Done()
		_ = capture.Close()
		_ = speaker.Close()
	})
	session.run.Go(session.readCapture)
	return session, nil
}

func (session *Session) readCapture() {
	defer session.cancel()
	for {
		var frame [frameSamples * 2]byte
		if _, err := io.ReadFull(session.capture, frame[:]); err != nil {
			return
		}
		pcm := make([]int16, frameSamples)
		for index := range pcm {
			pcm[index] = int16(binary.LittleEndian.Uint16(frame[index*2:]))
		}
		select {
		case session.frames <- pcm:
		case <-session.ctx.Done():
			return
		}
	}
}

// Codec reports the on-wire sample representation.
func (session *Session) Codec() string { return "PCM" }

// ReadPCM returns a 20 ms frame of signed mono PCM from the call.
func (session *Session) ReadPCM(ctx context.Context) ([]int16, error) {
	if session.ctx.Err() != nil {
		return nil, io.EOF
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-session.ctx.Done():
		return nil, io.EOF
	case pcm := <-session.frames:
		return pcm, nil
	}
}

// WritePCM sends signed mono PCM into the modem's voice call.
func (session *Session) WritePCM(samples []int16) error {
	if err := session.ctx.Err(); err != nil {
		return err
	}
	session.writeMu.Lock()
	defer session.writeMu.Unlock()
	if err := session.speaker.SetWriteDeadline(time.Now().Add(500 * time.Millisecond)); err != nil {
		return err
	}
	payload := make([]byte, 2*len(samples))
	for index, sample := range samples {
		binary.LittleEndian.PutUint16(payload[index*2:], uint16(sample))
	}
	_, err := session.speaker.Write(payload)
	return err
}

// Close terminates both ALSA processes and releases the sound device.
func (session *Session) Close() error {
	session.cancel()
	session.run.Wait()
	return nil
}

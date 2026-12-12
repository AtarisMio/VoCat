package cellularpcm

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestPCMAudioPipesAndProcessCleanup(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("test fixtures require Unix process pipes")
	}
	root := t.TempDir()
	t.Setenv("VOCAT_TEST_CAPTURE", filepath.Join(root, "capture.pcm"))
	t.Setenv("VOCAT_TEST_PLAYBACK", filepath.Join(root, "playback.pcm"))
	input := make([]byte, frameSamples*2)
	binary.LittleEndian.PutUint16(input, uint16(1234))
	if err := os.WriteFile(os.Getenv("VOCAT_TEST_CAPTURE"), input, 0600); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(root, "capture")
	play := filepath.Join(root, "playback")
	if err := os.WriteFile(record, []byte("#!/bin/sh\nexec /bin/cat \"$VOCAT_TEST_CAPTURE\" /dev/zero\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(play, []byte("#!/bin/sh\nexec /bin/cat > \"$VOCAT_TEST_PLAYBACK\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	session, err := openSession(ctx, "hw:1,0", record, play)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	frame, err := session.ReadPCM(ctx)
	if err != nil || len(frame) != frameSamples || frame[0] != 1234 {
		t.Fatalf("unexpected capture: %v, %v", frame, err)
	}
	if err := session.WritePCM([]int16{1, -2, 32767}); err != nil {
		t.Fatal(err)
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		result, _ := os.ReadFile(os.Getenv("VOCAT_TEST_PLAYBACK"))
		if bytes.Equal(result, []byte{1, 0, 254, 255, 255, 127}) {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("unexpected playback bytes: %x", result)
		case <-ticker.C:
		}
	}
	cancel()
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := session.ReadPCM(context.Background()); !errors.Is(err, io.EOF) {
		t.Fatalf("closed input returned %v, want EOF", err)
	}
}

//go:build !linux

package serial

import (
	"errors"
	"time"
)

var errUnsupported = errors.New("EC20 USB serial requires Linux")

type Port struct{}

func Open(string, int) (*Port, error)            { return nil, errUnsupported }
func (*Port) Read([]byte) (int, error)           { return 0, errUnsupported }
func (*Port) Write([]byte) (int, error)          { return 0, errUnsupported }
func (*Port) Drain() error                       { return errUnsupported }
func (*Port) ResetInputBuffer() error            { return errUnsupported }
func (*Port) SetReadTimeout(time.Duration) error { return errUnsupported }
func (*Port) Close() error                       { return nil }

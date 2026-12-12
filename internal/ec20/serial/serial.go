// Package serial implements the Linux EC20 USB serial transport.
package serial

import "time"

// NoTimeout blocks Read until data, a device error, or Close.
const NoTimeout time.Duration = -1

//go:build !linux

package tgadapter

import "io"

// NewTerminalInput fails closed on platforms without a cancellable terminal
// input backend.
func NewTerminalInput(_ int, _ io.Writer) (PromptInput, error) {
	return nil, ErrUnsupportedTerminal
}

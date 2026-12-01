//go:build linux

package tgadapter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"golang.org/x/sys/unix"
)

const terminalPollTimeoutMs = 50

// TerminalInput implements PromptInput for Linux TTY file descriptors using
// unix.Poll so context cancellation aborts reads immediately without leaving a
// blocked background goroutine.
type TerminalInput struct {
	fd  int
	out io.Writer
}

// NewTerminalInput validates that fd refers to an interactive terminal and
// returns a cancellable TerminalInput.
func NewTerminalInput(fd int, out io.Writer) (*TerminalInput, error) {
	if fd < 0 {
		return nil, ErrNotATerminal
	}
	if _, err := unix.IoctlGetTermios(fd, unix.TCGETS); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotATerminal, err)
	}
	if out == nil {
		out = io.Discard
	}
	return &TerminalInput{fd: fd, out: out}, nil
}

// ReadLine writes prompt to out, optionally disables terminal echo when secret
// is true (always restoring termios on return), and polls fd until a line is
// read, EOF occurs, or ctx is canceled.
func (t *TerminalInput) ReadLine(ctx context.Context, prompt string, secret bool) (string, error) {
	if t == nil {
		return "", errors.New("tgadapter: nil terminal input")
	}
	if ctx == nil {
		return "", errors.New("tgadapter: ctx must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	if secret {
		orig, err := unix.IoctlGetTermios(t.fd, unix.TCGETS)
		if err != nil {
			return "", fmt.Errorf("tgadapter: get terminal attributes: %w", err)
		}
		noEcho := *orig
		noEcho.Lflag &^= unix.ECHO
		noEcho.Lflag |= unix.ICANON | unix.ISIG
		noEcho.Iflag |= unix.ICRNL
		if err := unix.IoctlSetTermios(t.fd, unix.TCSETS, &noEcho); err != nil {
			return "", fmt.Errorf("tgadapter: disable terminal echo: %w", err)
		}
		defer func() {
			_ = unix.IoctlSetTermios(t.fd, unix.TCSETS, orig)
			_, _ = io.WriteString(t.out, "\n")
		}()
	}

	if prompt != "" {
		if _, err := io.WriteString(t.out, prompt); err != nil {
			return "", err
		}
	}

	var buf []byte
	var b [1]byte
	pollFds := []unix.PollFd{{
		Fd:     int32(t.fd),
		Events: unix.POLLIN,
	}}

	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		pollFds[0].Revents = 0
		n, err := unix.Poll(pollFds, terminalPollTimeoutMs)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return "", fmt.Errorf("tgadapter: poll terminal input: %w", err)
		}
		if n == 0 {
			continue
		}
		if pollFds[0].Revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
			return "", errors.New("tgadapter: terminal input error")
		}
		if pollFds[0].Revents&(unix.POLLIN|unix.POLLHUP) != 0 {
			nr, rErr := unix.Read(t.fd, b[:])
			if rErr != nil {
				if errors.Is(rErr, unix.EINTR) || errors.Is(rErr, unix.EAGAIN) {
					time.Sleep(5 * time.Millisecond)
					continue
				}
				return "", fmt.Errorf("tgadapter: read terminal input: %w", rErr)
			}
			if nr == 0 {
				if len(buf) == 0 {
					return "", io.EOF
				}
				return string(buf), nil
			}
			if b[0] == '\n' || b[0] == '\r' {
				return string(buf), nil
			}
			buf = append(buf, b[0])
		}
	}
}

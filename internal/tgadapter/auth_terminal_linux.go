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

type linuxTermOps struct {
	getTermios func(fd int) (*unix.Termios, error)
	setTermios func(fd int, t *unix.Termios) error
	poll       func(fds []unix.PollFd, timeout int) (int, error)
	read       func(fd int, p []byte) (int, error)
}

func defaultLinuxTermOps() linuxTermOps {
	return linuxTermOps{
		getTermios: func(fd int) (*unix.Termios, error) {
			return unix.IoctlGetTermios(fd, unix.TCGETS)
		},
		setTermios: func(fd int, t *unix.Termios) error {
			return unix.IoctlSetTermios(fd, unix.TCSETS, t)
		},
		poll: unix.Poll,
		read: unix.Read,
	}
}

// TerminalInput implements PromptInput for Linux TTY file descriptors using
// unix.Poll so context cancellation aborts reads immediately without leaving a
// blocked background goroutine.
type TerminalInput struct {
	fd  int
	out io.Writer
	ops linuxTermOps
}

// NewTerminalInput validates that fd refers to an interactive terminal and
// returns a cancellable TerminalInput.
func NewTerminalInput(fd int, out io.Writer) (*TerminalInput, error) {
	if fd < 0 {
		return nil, ErrNotATerminal
	}
	if out == nil {
		return nil, errors.New("tgadapter: terminal output writer must not be nil")
	}
	ops := defaultLinuxTermOps()
	if _, err := ops.getTermios(fd); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotATerminal, err)
	}
	return &TerminalInput{fd: fd, out: out, ops: ops}, nil
}

// ReadLine writes prompt to out, optionally disables terminal echo when secret
// is true (always restoring termios on return and propagating any restoration
// error), and polls fd until a line is read, EOF occurs, or ctx is canceled.
func (t *TerminalInput) ReadLine(ctx context.Context, prompt string, secret bool) (line string, err error) {
	if t == nil {
		return "", errors.New("tgadapter: nil terminal input")
	}
	if t.out == nil {
		return "", errors.New("tgadapter: terminal output writer must not be nil")
	}
	if ctx == nil {
		return "", errors.New("tgadapter: ctx must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	ops := t.ops
	if ops.getTermios == nil {
		ops = defaultLinuxTermOps()
	}

	if secret {
		orig, gErr := ops.getTermios(t.fd)
		if gErr != nil {
			return "", fmt.Errorf("tgadapter: get terminal attributes: %w", gErr)
		}
		noEcho := *orig
		noEcho.Lflag &^= unix.ECHO
		noEcho.Lflag |= unix.ICANON | unix.ISIG
		noEcho.Iflag |= unix.ICRNL
		if sErr := ops.setTermios(t.fd, &noEcho); sErr != nil {
			return "", fmt.Errorf("tgadapter: disable terminal echo: %w", sErr)
		}
		defer func() {
			if rErr := ops.setTermios(t.fd, orig); rErr != nil {
				restoreErr := fmt.Errorf("tgadapter: restore terminal attributes: %w", rErr)
				err = errors.Join(err, restoreErr)
				line = ""
				return
			}
			if _, wErr := io.WriteString(t.out, "\n"); wErr != nil {
				writeErr := fmt.Errorf("tgadapter: write terminal newline: %w", wErr)
				err = errors.Join(err, writeErr)
				line = ""
			}
		}()
	}

	if prompt != "" {
		if _, wErr := io.WriteString(t.out, prompt); wErr != nil {
			return "", wErr
		}
	}

	var buf []byte
	var b [1]byte
	pollFds := []unix.PollFd{{
		Fd:     int32(t.fd),
		Events: unix.POLLIN,
	}}

	for {
		if cErr := ctx.Err(); cErr != nil {
			return "", cErr
		}
		pollFds[0].Revents = 0
		n, pErr := ops.poll(pollFds, terminalPollTimeoutMs)
		if pErr != nil {
			if errors.Is(pErr, unix.EINTR) {
				continue
			}
			return "", fmt.Errorf("tgadapter: poll terminal input: %w", pErr)
		}
		if n == 0 {
			continue
		}
		if pollFds[0].Revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
			return "", errors.New("tgadapter: terminal input error")
		}
		if pollFds[0].Revents&(unix.POLLIN|unix.POLLHUP) != 0 {
			nr, rErr := ops.read(t.fd, b[:])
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

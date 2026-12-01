package tgadapter

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/tg"
)

type stubPromptInput struct {
	fn func(ctx context.Context, prompt string, secret bool) (string, error)
}

func (s *stubPromptInput) ReadLine(ctx context.Context, prompt string, secret bool) (string, error) {
	return s.fn(ctx, prompt, secret)
}

func TestInteractiveAuthenticatorPromptsAndValidation(t *testing.T) {
	ctx := context.Background()
	var out bytes.Buffer

	var sawSecret bool
	auth, err := NewInteractiveAuthenticator(&stubPromptInput{
		fn: func(_ context.Context, prompt string, secret bool) (string, error) {
			sawSecret = secret
			switch {
			case strings.Contains(prompt, "phone"):
				return "  +628123456789 \n", nil
			case strings.Contains(prompt, "code"):
				return " 12345 ", nil
			case strings.Contains(prompt, "2FA"):
				return "my secret pass\r\n", nil
			case strings.Contains(prompt, "Terms"):
				return "yes", nil
			default:
				return "", errors.New("unexpected prompt")
			}
		},
	}, &out)
	if err != nil {
		t.Fatalf("NewInteractiveAuthenticator: %v", err)
	}

	phone, err := auth.Phone(ctx)
	if err != nil || phone != "+628123456789" || sawSecret {
		t.Fatalf("Phone = (%q, %v, secret=%v)", phone, err, sawSecret)
	}
	code, err := auth.Code(ctx, &tg.AuthSentCode{})
	if err != nil || code != "12345" || sawSecret {
		t.Fatalf("Code = (%q, %v, secret=%v)", code, err, sawSecret)
	}
	pass, err := auth.Password(ctx)
	if err != nil || pass != "my secret pass" || !sawSecret {
		t.Fatalf("Password = (%q, %v, secret=%v)", pass, err, sawSecret)
	}

	tos := tg.HelpTermsOfService{Text: "Be nice."}
	if err := auth.AcceptTermsOfService(ctx, tos); err != nil {
		t.Fatalf("AcceptTermsOfService(yes): %v", err)
	}
	if !strings.Contains(out.String(), "Be nice.") {
		t.Fatalf("expected TOS text in output, got %q", out.String())
	}

	if _, err := auth.SignUp(ctx); !errors.Is(err, ErrSignUpDisabled) {
		t.Fatalf("SignUp = %v, want ErrSignUpDisabled", err)
	}
}

func TestInteractiveAuthenticatorRejectionsAndEmptyInput(t *testing.T) {
	ctx := context.Background()

	emptyAuth, err := NewInteractiveAuthenticator(&stubPromptInput{
		fn: func(context.Context, string, bool) (string, error) {
			return "   ", nil
		},
	}, io.Discard)
	if err != nil {
		t.Fatalf("NewInteractiveAuthenticator: %v", err)
	}

	if _, err := emptyAuth.Phone(ctx); !errors.Is(err, ErrEmptyAuthInput) {
		t.Fatalf("empty Phone = %v, want ErrEmptyAuthInput", err)
	}
	if _, err := emptyAuth.Code(ctx, &tg.AuthSentCode{}); !errors.Is(err, ErrEmptyAuthInput) {
		t.Fatalf("empty Code = %v, want ErrEmptyAuthInput", err)
	}
	if err := emptyAuth.AcceptTermsOfService(ctx, tg.HelpTermsOfService{Text: "Terms"}); !errors.Is(err, ErrTermsRejected) {
		t.Fatalf("empty TOS = %v, want ErrTermsRejected", err)
	}

	emptyPassAuth, err := NewInteractiveAuthenticator(&stubPromptInput{
		fn: func(context.Context, string, bool) (string, error) {
			return "\r\n", nil
		},
	}, io.Discard)
	if err != nil {
		t.Fatalf("NewInteractiveAuthenticator: %v", err)
	}
	if _, err := emptyPassAuth.Password(ctx); !errors.Is(err, ErrEmptyAuthInput) {
		t.Fatalf("empty Password = %v, want ErrEmptyAuthInput", err)
	}

	noAuth, err := NewInteractiveAuthenticator(&stubPromptInput{
		fn: func(context.Context, string, bool) (string, error) {
			return "no", nil
		},
	}, io.Discard)
	if err != nil {
		t.Fatalf("NewInteractiveAuthenticator: %v", err)
	}
	if err := noAuth.AcceptTermsOfService(ctx, tg.HelpTermsOfService{Text: "Terms"}); !errors.Is(err, ErrTermsRejected) {
		t.Fatalf("TOS 'no' = %v, want ErrTermsRejected", err)
	}
}

func TestInteractiveAuthenticatorCancellation(t *testing.T) {
	blockingAuth, err := NewInteractiveAuthenticator(&stubPromptInput{
		fn: func(ctx context.Context, _ string, _ bool) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		},
	}, io.Discard)
	if err != nil {
		t.Fatalf("NewInteractiveAuthenticator: %v", err)
	}

	steps := []struct {
		name string
		fn   func(context.Context) error
	}{
		{"Phone", func(ctx context.Context) error { _, err := blockingAuth.Phone(ctx); return err }},
		{"Code", func(ctx context.Context) error { _, err := blockingAuth.Code(ctx, &tg.AuthSentCode{}); return err }},
		{"Password", func(ctx context.Context) error { _, err := blockingAuth.Password(ctx); return err }},
		{"TOS", func(ctx context.Context) error {
			return blockingAuth.AcceptTermsOfService(ctx, tg.HelpTermsOfService{Text: "Terms"})
		}},
	}

	for _, st := range steps {
		t.Run(st.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			err := st.fn(ctx)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s cancel = %v, want context.DeadlineExceeded", st.name, err)
			}
		})
	}
}

func TestTerminalInputRejectsNonTTY(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer func() {
		_ = r.Close()
		_ = w.Close()
	}()

	_, err = NewTerminalInput(int(r.Fd()), io.Discard)
	if !errors.Is(err, ErrNotATerminal) && !errors.Is(err, ErrUnsupportedTerminal) {
		t.Fatalf("NewTerminalInput(pipe) = %v, want ErrNotATerminal or ErrUnsupportedTerminal", err)
	}
}

type failingWriter struct {
	err error
}

func (f failingWriter) Write([]byte) (int, error) {
	return 0, f.err
}

func TestNewInteractiveAuthenticatorRejectsNilWriter(t *testing.T) {
	_, err := NewInteractiveAuthenticator(&stubPromptInput{}, nil)
	if err == nil {
		t.Fatal("expected error for nil output writer")
	}

	// Struct literal without out must also fail closed on AcceptTermsOfService.
	auth := &InteractiveAuthenticator{
		input: &stubPromptInput{
			fn: func(context.Context, string, bool) (string, error) {
				t.Fatal("ReadLine must not be called when output writer is nil")
				return "yes", nil
			},
		},
	}
	if err := auth.AcceptTermsOfService(context.Background(), tg.HelpTermsOfService{Text: "Terms"}); err == nil {
		t.Fatal("expected error when InteractiveAuthenticator.out is nil")
	}
}

func TestAcceptTermsOfServiceFailingWriterDoesNotPrompt(t *testing.T) {
	writeErr := errors.New("stdout broken")
	promptCalled := false
	auth, err := NewInteractiveAuthenticator(&stubPromptInput{
		fn: func(context.Context, string, bool) (string, error) {
			promptCalled = true
			return "yes", nil
		},
	}, failingWriter{err: writeErr})
	if err != nil {
		t.Fatalf("NewInteractiveAuthenticator: %v", err)
	}

	err = auth.AcceptTermsOfService(context.Background(), tg.HelpTermsOfService{Text: "Terms body"})
	if !errors.Is(err, writeErr) {
		t.Fatalf("AcceptTermsOfService error = %v, want %v", err, writeErr)
	}
	if promptCalled {
		t.Fatal("ReadLine must not be called when displaying Terms of Service fails")
	}
}

func TestAcceptTermsOfServiceEmptyTextDoesNotPrompt(t *testing.T) {
	promptCalled := false
	auth, err := NewInteractiveAuthenticator(&stubPromptInput{
		fn: func(context.Context, string, bool) (string, error) {
			promptCalled = true
			return "yes", nil
		},
	}, io.Discard)
	if err != nil {
		t.Fatalf("NewInteractiveAuthenticator: %v", err)
	}

	for _, text := range []string{"", "   \n\t"} {
		err := auth.AcceptTermsOfService(context.Background(), tg.HelpTermsOfService{Text: text})
		if !errors.Is(err, ErrEmptyTermsOfService) {
			t.Fatalf("AcceptTermsOfService(%q) = %v, want ErrEmptyTermsOfService", text, err)
		}
		if promptCalled {
			t.Fatalf("ReadLine must not be called for empty TOS text %q", text)
		}
	}
}

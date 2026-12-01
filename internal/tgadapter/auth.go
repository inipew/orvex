package tgadapter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
)

var (
	// ErrSignUpDisabled is returned whenever gotd requests new-account sign-up.
	ErrSignUpDisabled = errors.New("tgadapter: account sign-up is disabled")
	// ErrTermsRejected is returned when the operator does not explicitly accept TOS.
	ErrTermsRejected = errors.New("tgadapter: terms of service were not accepted")
	// ErrEmptyTermsOfService is returned when Telegram sends an empty TOS text.
	ErrEmptyTermsOfService = errors.New("tgadapter: terms of service text is empty")
	// ErrEmptyAuthInput is returned when a required auth prompt receives empty input.
	ErrEmptyAuthInput = errors.New("tgadapter: empty authentication input")
	// ErrNotATerminal is returned when interactive auth is attempted without a TTY.
	ErrNotATerminal = errors.New("tgadapter: interactive authentication requires a terminal (TTY)")
	// ErrUnsupportedTerminal is returned on platforms without a cancellable terminal backend.
	ErrUnsupportedTerminal = errors.New("tgadapter: cancellable terminal input is not supported on this platform")
)

// PromptInput abstracts cancellable interactive prompt reading so production
// terminal polling and deterministic unit tests share the same authenticator.
type PromptInput interface {
	ReadLine(ctx context.Context, prompt string, secret bool) (string, error)
}

var _ auth.UserAuthenticator = (*InteractiveAuthenticator)(nil)

// InteractiveAuthenticator implements gotd's auth.UserAuthenticator using a
// context-cancellable PromptInput backend.
type InteractiveAuthenticator struct {
	input PromptInput
	out   io.Writer
}

// NewInteractiveAuthenticator constructs an InteractiveAuthenticator.
// Both input and out must be non-nil so prompts and Terms of Service notices
// are never silently discarded.
func NewInteractiveAuthenticator(input PromptInput, out io.Writer) (*InteractiveAuthenticator, error) {
	if input == nil {
		return nil, errors.New("tgadapter: prompt input must not be nil")
	}
	if out == nil {
		return nil, errors.New("tgadapter: output writer must not be nil")
	}
	return &InteractiveAuthenticator{
		input: input,
		out:   out,
	}, nil
}

// Phone prompts for the Telegram account phone number.
func (a *InteractiveAuthenticator) Phone(ctx context.Context) (string, error) {
	if a == nil || a.input == nil {
		return "", errors.New("tgadapter: authenticator is not initialized")
	}
	line, err := a.input.ReadLine(ctx, "Telegram phone number (international format): ", false)
	if err != nil {
		return "", fmt.Errorf("tgadapter: read phone: %w", err)
	}
	phone := strings.TrimSpace(line)
	if phone == "" {
		return "", fmt.Errorf("tgadapter: phone: %w", ErrEmptyAuthInput)
	}
	return phone, nil
}

// Code prompts for the Telegram login verification code.
func (a *InteractiveAuthenticator) Code(ctx context.Context, _ *tg.AuthSentCode) (string, error) {
	if a == nil || a.input == nil {
		return "", errors.New("tgadapter: authenticator is not initialized")
	}
	line, err := a.input.ReadLine(ctx, "Telegram login code: ", false)
	if err != nil {
		return "", fmt.Errorf("tgadapter: read login code: %w", err)
	}
	code := strings.TrimSpace(line)
	if code == "" {
		return "", fmt.Errorf("tgadapter: login code: %w", ErrEmptyAuthInput)
	}
	return code, nil
}

// Password prompts for the optional Telegram 2FA password without terminal echo.
func (a *InteractiveAuthenticator) Password(ctx context.Context) (string, error) {
	if a == nil || a.input == nil {
		return "", errors.New("tgadapter: authenticator is not initialized")
	}
	line, err := a.input.ReadLine(ctx, "Telegram 2FA password: ", true)
	if err != nil {
		return "", fmt.Errorf("tgadapter: read 2FA password: %w", err)
	}
	password := strings.TrimRight(line, "\r\n")
	if password == "" {
		return "", fmt.Errorf("tgadapter: 2FA password: %w", ErrEmptyAuthInput)
	}
	return password, nil
}

// AcceptTermsOfService displays Telegram's terms and requires explicit affirmative input.
func (a *InteractiveAuthenticator) AcceptTermsOfService(ctx context.Context, tos tg.HelpTermsOfService) error {
	if a == nil || a.input == nil {
		return errors.New("tgadapter: authenticator is not initialized")
	}
	if a.out == nil {
		return errors.New("tgadapter: output writer must not be nil")
	}
	if strings.TrimSpace(tos.Text) == "" {
		return ErrEmptyTermsOfService
	}
	if _, err := fmt.Fprintf(a.out, "\n--- Telegram Terms of Service ---\n%s\n---------------------------------\n", tos.Text); err != nil {
		return fmt.Errorf("tgadapter: display terms of service: %w", err)
	}
	line, err := a.input.ReadLine(ctx, "Accept Telegram Terms of Service? [y/N]: ", false)
	if err != nil {
		return fmt.Errorf("tgadapter: read terms acceptance: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return nil
	default:
		return ErrTermsRejected
	}
}

// SignUp refuses new Telegram account registration.
func (a *InteractiveAuthenticator) SignUp(context.Context) (auth.UserInfo, error) {
	return auth.UserInfo{}, ErrSignUpDisabled
}

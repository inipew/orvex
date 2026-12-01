package runtime

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// FlagKind specifies whether a CLI-style command flag is boolean or string-valued.
type FlagKind uint8

const (
	FlagBool FlagKind = iota + 1
	FlagString
)

// FlagSpec declares an accepted command flag.
type FlagSpec struct {
	Name       string
	Short      string
	Kind       FlagKind
	Repeatable bool
}

// FlagValue stores the parsed value(s) of a declared command flag.
type FlagValue struct {
	Bool   bool
	String string
	Values []string
	Set    bool
}

// ParseResult contains the parsed command trigger, normalized command name,
// positional arguments, and validated flags.
type ParseResult struct {
	Prefix  string
	Command string
	Args    []string
	Flags   map[string]FlagValue
}

var (
	// ErrNotACommand indicates the message text does not start with any configured prefix.
	ErrNotACommand = errors.New("runtime: text does not match any command prefix")
	// ErrUnterminatedQuote indicates an unclosed single or double quote in command input.
	ErrUnterminatedQuote = errors.New("runtime: unterminated quote in command arguments")
	// ErrUnknownFlag indicates a flag not declared in the command's FlagSpec.
	ErrUnknownFlag = errors.New("runtime: unknown command flag")
	// ErrDuplicateFlag indicates a non-repeatable flag was supplied more than once.
	ErrDuplicateFlag = errors.New("runtime: duplicate command flag")
	// ErrMissingFlagValue indicates a string-valued flag lacked its value argument.
	ErrMissingFlagValue = errors.New("runtime: missing value for command flag")
	// ErrInvalidFlagSpec indicates a command declared duplicate or invalid FlagSpec definitions.
	ErrInvalidFlagSpec = errors.New("runtime: invalid flag specification")
)

// ValidateFlagSpecs verifies that all FlagSpec entries have non-empty unique
// names, unique short names (when non-empty), and a valid FlagKind.
func ValidateFlagSpecs(specs []FlagSpec) error {
	names := make(map[string]struct{}, len(specs))
	shorts := make(map[string]struct{}, len(specs))
	for i, sp := range specs {
		if sp.Name == "" {
			return fmt.Errorf("%w: flag[%d] name must not be empty", ErrInvalidFlagSpec, i)
		}
		if _, dup := names[sp.Name]; dup {
			return fmt.Errorf("%w: duplicate flag name %q", ErrInvalidFlagSpec, sp.Name)
		}
		names[sp.Name] = struct{}{}

		if sp.Short != "" {
			if _, dup := shorts[sp.Short]; dup {
				return fmt.Errorf("%w: duplicate short flag %q", ErrInvalidFlagSpec, sp.Short)
			}
			shorts[sp.Short] = struct{}{}
		}

		if sp.Kind != FlagBool && sp.Kind != FlagString {
			return fmt.Errorf("%w: unknown FlagKind %d for flag %q", ErrInvalidFlagSpec, sp.Kind, sp.Name)
		}
	}
	return nil
}

// ExtractCommandName extracts the lowercase command token if rawText starts
// with one of prefixes, without validating flags. Returns "" if not a command.
func ExtractCommandName(rawText string, prefixes []string) string {
	if len(prefixes) == 0 {
		return ""
	}
	trimmed := strings.TrimSpace(rawText)
	if trimmed == "" {
		return ""
	}
	matchedPrefix := matchLongestPrefix(trimmed, prefixes)
	if matchedPrefix == "" {
		return ""
	}
	rest := strings.TrimSpace(trimmed[len(matchedPrefix):])
	if rest == "" {
		return ""
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return ""
	}
	return strings.ToLower(fields[0])
}

// ParseCommand matches rawText against prefixes (longest-prefix match),
// tokenizes quoted arguments in pure Go, and validates flags against specs.
func ParseCommand(rawText string, prefixes []string, specs []FlagSpec) (ParseResult, error) {
	if len(prefixes) == 0 {
		return ParseResult{}, errors.New("runtime: prefixes must not be empty")
	}
	if err := ValidateFlagSpecs(specs); err != nil {
		return ParseResult{}, err
	}

	trimmed := strings.TrimSpace(rawText)
	if trimmed == "" {
		return ParseResult{}, ErrNotACommand
	}

	matchedPrefix := matchLongestPrefix(trimmed, prefixes)
	if matchedPrefix == "" {
		return ParseResult{}, ErrNotACommand
	}

	rest := strings.TrimSpace(trimmed[len(matchedPrefix):])
	if rest == "" {
		return ParseResult{}, ErrNotACommand
	}

	tokens, err := tokenizeCommand(rest)
	if err != nil {
		return ParseResult{}, err
	}
	if len(tokens) == 0 || tokens[0] == "" {
		return ParseResult{}, ErrNotACommand
	}

	cmd := strings.ToLower(tokens[0])
	byName := make(map[string]FlagSpec, len(specs))
	byShort := make(map[string]FlagSpec, len(specs))
	for _, sp := range specs {
		if sp.Name != "" {
			byName[sp.Name] = sp
		}
		if sp.Short != "" {
			byShort[sp.Short] = sp
		}
	}

	flags := make(map[string]FlagValue)
	args := make([]string, 0, len(tokens)-1)
	stopFlags := false

	for i := 1; i < len(tokens); i++ {
		tok := tokens[i]
		if !stopFlags && tok == "--" {
			stopFlags = true
			continue
		}
		if !stopFlags && strings.HasPrefix(tok, "--") && len(tok) > 2 {
			body := tok[2:]
			name, inlineVal, hasEq := strings.Cut(body, "=")
			spec, ok := byName[name]
			if !ok {
				return ParseResult{}, fmt.Errorf("%w: --%s", ErrUnknownFlag, name)
			}
			var err error
			i, err = applyFlagToken(spec, inlineVal, hasEq, tokens, i, flags)
			if err != nil {
				return ParseResult{}, err
			}
			continue
		}
		if !stopFlags && strings.HasPrefix(tok, "-") && len(tok) > 1 {
			body := tok[1:]
			short, inlineVal, hasEq := strings.Cut(body, "=")
			spec, ok := byShort[short]
			if !ok {
				return ParseResult{}, fmt.Errorf("%w: -%s", ErrUnknownFlag, short)
			}
			var err error
			i, err = applyFlagToken(spec, inlineVal, hasEq, tokens, i, flags)
			if err != nil {
				return ParseResult{}, err
			}
			continue
		}
		args = append(args, tok)
	}

	return ParseResult{
		Prefix:  matchedPrefix,
		Command: cmd,
		Args:    args,
		Flags:   flags,
	}, nil
}

func matchLongestPrefix(s string, prefixes []string) string {
	sorted := make([]string, len(prefixes))
	copy(sorted, prefixes)
	sort.Slice(sorted, func(i, j int) bool {
		return len(sorted[i]) > len(sorted[j])
	})
	for _, p := range sorted {
		if p != "" && strings.HasPrefix(s, p) {
			return p
		}
	}
	return ""
}

func applyFlagToken(
	spec FlagSpec,
	inlineVal string,
	hasEq bool,
	tokens []string,
	idx int,
	flags map[string]FlagValue,
) (int, error) {
	prev, exists := flags[spec.Name]
	if exists && !spec.Repeatable {
		return idx, fmt.Errorf("%w: --%s", ErrDuplicateFlag, spec.Name)
	}

	if spec.Kind == FlagBool || spec.Kind == 0 {
		val := true
		if hasEq {
			switch strings.ToLower(inlineVal) {
			case "true", "1", "yes":
				val = true
			case "false", "0", "no":
				val = false
			default:
				return idx, fmt.Errorf("%w: invalid boolean value %q for --%s", ErrMissingFlagValue, inlineVal, spec.Name)
			}
		}
		prev.Bool = val
		prev.Set = true
		flags[spec.Name] = prev
		return idx, nil
	}

	var val string
	if hasEq {
		val = inlineVal
	} else {
		if idx+1 >= len(tokens) {
			return idx, fmt.Errorf("%w: --%s", ErrMissingFlagValue, spec.Name)
		}
		idx++
		val = tokens[idx]
	}
	prev.String = val
	prev.Values = append(prev.Values, val)
	prev.Set = true
	flags[spec.Name] = prev
	return idx, nil
}

func tokenizeCommand(input string) ([]string, error) {
	var tokens []string
	var cur strings.Builder
	inToken := false
	var quote rune
	escaped := false
	for _, r := range input {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			inToken = true
			continue
		}
		if quote == '"' {
			if r == '\\' {
				escaped = true
				continue
			}
			if r == '"' {
				quote = 0
				continue
			}
			cur.WriteRune(r)
			inToken = true
			continue
		}
		if quote == '\'' {
			if r == '\'' {
				quote = 0
				continue
			}
			cur.WriteRune(r)
			inToken = true
			continue
		}
		if r == '"' || r == '\'' {
			quote = r
			inToken = true
			continue
		}
		if unicode.IsSpace(r) {
			if inToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inToken = false
			}
			continue
		}
		cur.WriteRune(r)
		inToken = true
	}

	if quote != 0 || escaped {
		return nil, ErrUnterminatedQuote
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens, nil
}

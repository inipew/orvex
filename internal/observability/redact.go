package observability

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const redactedValue = "[REDACTED]"

// sensitiveKeyTokens contains normalized (lowercase, no separators) substrings
// that indicate a field name carries credentials, session material, or PII.
var sensitiveKeyTokens = []string{
	"password",
	"passwd",
	"secret",
	"token",
	"authkey",
	"session",
	"apihash",
	"apiid",
	"apikey",
	"privatekey",
	"encryptionkey",
	"passcode",
	"credential",
	"authorization",
	"cookie",
	"phone",
	"messagecontent",
	"messagetext",
}

// sensitiveExactKeys catches short/ambiguous field names only on exact normalized match.
var sensitiveExactKeys = map[string]struct{}{
	"key":  {},
	"code": {},
	"otp":  {},
	"pin":  {},
	"salt": {},
	"body": {},
	"text": {},
}

var (
	kvSecretPattern     = regexp.MustCompile(`(?i)\b(password|passwd|secret|token|auth_?key|api_?hash|api_?id|api_?key|session|passcode|credential|phone|key)\s*([:=])\s*("[^"]*"|'[^']*'|[^\s,;]+)`)
	bearerSecretPattern = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9\-._~+/]+=*`)
)

// IsSensitiveFieldName reports whether a field name must be redacted fail-closed.
func IsSensitiveFieldName(name string) bool {
	norm := normalizeKey(name)
	if norm == "" {
		return false
	}
	if _, ok := sensitiveExactKeys[norm]; ok {
		return true
	}
	for _, tok := range sensitiveKeyTokens {
		if strings.Contains(norm, tok) {
			return true
		}
	}
	return false
}

func normalizeKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
			b.WriteByte(c + ('a' - 'A'))
		case (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9'):
			b.WriteByte(c)
		}
	}
	return b.String()
}

// SanitizeText masks embedded key=value / key: value / Bearer secret patterns
// in free-form strings and error messages.
func SanitizeText(s string) string {
	if s == "" {
		return s
	}
	s = bearerSecretPattern.ReplaceAllString(s, "Bearer "+redactedValue)
	s = kvSecretPattern.ReplaceAllString(s, "${1}${2}"+redactedValue)
	return s
}

func sanitizeValue(v any, depth int) any {
	if v == nil {
		return nil
	}
	if depth > 8 {
		return redactedValue
	}

	if err, ok := v.(error); ok {
		return SanitizeText(err.Error())
	}

	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Ptr {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}

	switch rv.Kind() {
	case reflect.String:
		return SanitizeText(rv.String())
	case reflect.Map:
		if rv.IsNil() {
			return nil
		}
		out := make(map[string]any, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			k := fmt.Sprint(iter.Key().Interface())
			if IsSensitiveFieldName(k) {
				out[k] = redactedValue
				continue
			}
			out[k] = sanitizeValue(iter.Value().Interface(), depth+1)
		}
		return out
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			return nil
		}
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			// Raw byte slices may contain binary keys or payloads; redact fail-closed.
			return redactedValue
		}
		out := make([]any, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			out[i] = sanitizeValue(rv.Index(i).Interface(), depth+1)
		}
		return out
	case reflect.Struct:
		rt := rv.Type()
		out := make(map[string]any, rt.NumField())
		for i := 0; i < rt.NumField(); i++ {
			sf := rt.Field(i)
			if !sf.IsExported() {
				continue
			}
			name := sf.Name
			if tag := sf.Tag.Get("json"); tag != "" {
				if parts := strings.Split(tag, ","); parts[0] != "" && parts[0] != "-" {
					name = parts[0]
				}
			}
			if IsSensitiveFieldName(name) || IsSensitiveFieldName(sf.Name) {
				out[name] = redactedValue
				continue
			}
			out[name] = sanitizeValue(rv.Field(i).Interface(), depth+1)
		}
		return out
	default:
		return v
	}
}

func sanitizeField(f zapcore.Field) zapcore.Field {
	if IsSensitiveFieldName(f.Key) {
		return zap.String(f.Key, redactedValue)
	}
	switch f.Type {
	case zapcore.SkipType, zapcore.NamespaceType:
		return f
	case zapcore.BoolType,
		zapcore.Int64Type, zapcore.Int32Type, zapcore.Int16Type, zapcore.Int8Type,
		zapcore.Uint64Type, zapcore.Uint32Type, zapcore.Uint16Type, zapcore.Uint8Type, zapcore.UintptrType,
		zapcore.Float64Type, zapcore.Float32Type,
		zapcore.Complex128Type, zapcore.Complex64Type,
		zapcore.DurationType, zapcore.TimeType, zapcore.TimeFullType:
		return f
	case zapcore.StringType:
		return zap.String(f.Key, SanitizeText(f.String))
	case zapcore.ErrorType:
		if err, ok := f.Interface.(error); ok && err != nil {
			return zap.String(f.Key, SanitizeText(err.Error()))
		}
		return zap.String(f.Key, "<nil>")
	case zapcore.ByteStringType, zapcore.BinaryType, zapcore.StringerType, zapcore.InlineMarshalerType, zapcore.ArrayMarshalerType:
		// Fail closed: raw bytes, arbitrary fmt.Stringer, inline marshalers, and
		// custom array marshalers may emit unannotated secrets without key=value patterns.
		return zap.String(f.Key, redactedValue)
	case zapcore.ObjectMarshalerType:
		if om, ok := f.Interface.(zapcore.ObjectMarshaler); ok && om != nil {
			enc := zapcore.NewMapObjectEncoder()
			if err := om.MarshalLogObject(enc); err != nil {
				return zap.String(f.Key, redactedValue)
			}
			return zap.Any(f.Key, sanitizeValue(enc.Fields, 0))
		}
		return zap.String(f.Key, redactedValue)
	case zapcore.ReflectType:
		return zap.Any(f.Key, sanitizeValue(f.Interface, 0))
	default:
		// Fail closed on UnknownType or any unrecognized FieldType.
		return zap.String(f.Key, redactedValue)
	}
}

func sanitizeFields(fields []zapcore.Field) []zapcore.Field {
	if len(fields) == 0 {
		return nil
	}
	out := make([]zapcore.Field, len(fields))
	for i, f := range fields {
		out[i] = sanitizeField(f)
	}
	return out
}

type redactingCore struct {
	next zapcore.Core
}

func (c *redactingCore) Enabled(lvl zapcore.Level) bool {
	return c.next.Enabled(lvl)
}

func (c *redactingCore) With(fields []zapcore.Field) zapcore.Core {
	return &redactingCore{next: c.next.With(sanitizeFields(fields))}
}

func (c *redactingCore) Check(ent zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(ent.Level) {
		return ce.AddCore(ent, c)
	}
	return ce
}

func (c *redactingCore) Write(ent zapcore.Entry, fields []zapcore.Field) error {
	ent.Message = SanitizeText(ent.Message)
	return c.next.Write(ent, sanitizeFields(fields))
}

func (c *redactingCore) Sync() error {
	return c.next.Sync()
}

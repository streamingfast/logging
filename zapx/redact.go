package zapx

import (
	"bytes"
	"encoding"
	"encoding/json"
	"maps"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const (
	// redactTag is the struct tag key marking a field as sensitive, `redact:"secret"`.
	redactTag = "redact"

	// redactTagSecret is the [redactTag] value marking a field as a secret.
	redactTagSecret = "secret"

	// redactUnserializable is returned by [RedactedValue] when the value cannot be
	// represented as JSON.
	redactUnserializable = "<unserializable value>"
)

// RedactedValue returns a copy of v as generic JSON data (maps, slices, scalars) where every
// struct field tagged `redact:"secret"` is masked, so a whole config struct can be handed
// to a logger (`zap.Reflect`, `zap.Any`) without leaking credentials. Tag a new sensitive
// field and it is covered automatically.
//
// String fields are masked like [RedactedString] (`***WXYZ`, or `***` when short, empty stays
// empty), any other non-nil tagged field is masked as `***`. Tagged fields are found through
// nested structs, embedded structs, pointers, interfaces, arrays, slices and maps, and the
// JSON names (`json:"name"` renames, `json:"-"` omissions) are honored. Unexported fields
// are never serialized, so they never leak.
//
// Only the JSON representation is redacted. A type serialized through its own
// [json.Marshaler] or [encoding.TextMarshaler] has a shape the tags cannot be matched to, so
// when it holds fields tagged as secret it is masked entirely as `***`.
//
// If v cannot be serialized to JSON, the placeholder string `<unserializable value>` is
// returned instead, it never panics.
//
// Example:
//
//	type Config struct {
//		Endpoint string `json:"endpoint"`
//		Key      string `json:"key" redact:"secret"`
//	}
//
//	logger.Info("starting", zap.Reflect("config", zapx.RedactedValue(cfg)))
//	// Logs: {"config": {"endpoint": "...", "key": "***WXYZ"}}
func RedactedValue(v any) (out any) {
	// A custom MarshalJSON implementation may panic, honor the "never panic" contract.
	defer func() {
		if recover() != nil {
			out = redactUnserializable
		}
	}()

	raw, err := json.Marshal(v)
	if err != nil {
		return redactUnserializable
	}

	// UseNumber keeps numbers as they were serialized, decoding them to float64 would
	// lose the precision of large integers in the logged output.
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&out); err != nil {
		return redactUnserializable
	}

	return redactData(reflect.ValueOf(v), out)
}

// ReflectRedacted creates a zap field named name holding v with every field tagged
// `redact:"secret"` masked, see [RedactedValue] for the exact rules.
//
// The redaction is lazy: [RedactedValue] (JSON round-trip and redaction walk) runs only
// when the entry is actually encoded, so a log call below the enabled level costs no more
// than building the field. The trade-off is that v is read at encode time, not at call
// time: mutating v (or what it points to) between the call and the encoding of the entry
// is visible in the output, and v must not be mutated concurrently with the logging call.
// Encoders that do not serialize the value (e.g. an in-memory observer) get a value that
// masks itself when marshaled to JSON.
//
// Example:
//
//	logger.Info("starting", zapx.ReflectRedacted("config", cfg))
//	// Logs: {"config": {"endpoint": "...", "key": "***WXYZ"}}
func ReflectRedacted(name string, v any) zap.Field {
	return zap.Field{Key: name, Type: zapcore.ReflectType, Interface: lazyRedacted{value: v}}
}

// lazyRedacted defers [RedactedValue] to the moment its JSON representation is requested.
type lazyRedacted struct {
	value any
}

// MarshalJSON implements [json.Marshaler]. It disables HTML escaping, like zap's reflected
// encoder does, so the output is identical to marshaling the eager [RedactedValue] result.
func (l lazyRedacted) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(RedactedValue(l.value)); err != nil {
		return nil, err
	}

	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// redactData walks the Go value alongside its generic JSON representation data and returns
// data with the fields tagged as secret masked (objects are mutated in place).
func redactData(value reflect.Value, data any) any {
	for value.IsValid() {
		// A custom marshaler decides the JSON shape on its own, so the tags cannot be
		// matched to it. Fail closed when it holds secrets rather than leaking them.
		if hasCustomMarshaler(value) && typeHasSecret(value.Type()) {
			return secretMask
		}

		if value.Kind() != reflect.Pointer && value.Kind() != reflect.Interface {
			break
		}

		if value.IsNil() {
			return data
		}
		value = value.Elem()
	}

	if !value.IsValid() {
		return data
	}

	switch value.Kind() {
	case reflect.Struct:
		if obj, ok := data.(map[string]any); ok {
			redactStruct(value, obj, false, nil)
		}
	case reflect.Slice, reflect.Array:
		items, ok := data.([]any)
		if !ok || len(items) != value.Len() {
			return data
		}
		for i, item := range items {
			items[i] = redactData(value.Index(i), item)
		}
	case reflect.Map:
		obj, ok := data.(map[string]any)
		if !ok {
			return data
		}
		for iter := value.MapRange(); iter.Next(); {
			key, ok := jsonMapKey(iter.Key())
			if !ok {
				continue
			}

			if item, found := obj[key]; found {
				obj[key] = redactData(iter.Value(), item)
			}
		}
	}

	return data
}

var (
	jsonMarshalerType = reflect.TypeFor[json.Marshaler]()
	textMarshalerType = reflect.TypeFor[encoding.TextMarshaler]()
)

// hasCustomMarshaler reports whether encoding/json serializes value through its own
// [json.Marshaler] or [encoding.TextMarshaler] implementation, a pointer receiver
// one being used only when value is addressable, as encoding/json does.
func hasCustomMarshaler(value reflect.Value) bool {
	typ := value.Type()
	for _, marshaler := range []reflect.Type{jsonMarshalerType, textMarshalerType} {
		if typ.Implements(marshaler) {
			return true
		}

		if typ.Kind() != reflect.Pointer && typ.Kind() != reflect.Interface && value.CanAddr() && reflect.PointerTo(typ).Implements(marshaler) {
			return true
		}
	}

	return false
}

// typeHasSecret reports whether typ holds, at any depth, a field tagged as secret.
func typeHasSecret(typ reflect.Type) bool {
	return typeHasSecretVisited(typ, map[reflect.Type]bool{})
}

func typeHasSecretVisited(typ reflect.Type, visited map[reflect.Type]bool) bool {
	if visited[typ] {
		return false
	}
	visited[typ] = true

	switch typ.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
		return typeHasSecretVisited(typ.Elem(), visited)
	case reflect.Struct:
		for field := range typ.Fields() {
			if field.Tag.Get(redactTag) == redactTagSecret || typeHasSecretVisited(field.Type, visited) {
				return true
			}
		}
	}

	return false
}

// jsonMapKey returns the object key encoding/json uses for a map key, following the same
// rules: string kinds as is, then [encoding.TextMarshaler], then integers.
func jsonMapKey(key reflect.Value) (string, bool) {
	if key.Kind() == reflect.String {
		return key.String(), true
	}

	if key.CanInterface() {
		if marshaler, ok := key.Interface().(encoding.TextMarshaler); ok {
			text, err := marshaler.MarshalText()
			return string(text), err == nil
		}
	}

	switch key.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(key.Int(), 10), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(key.Uint(), 10), true
	}

	return "", false
}

// redactStruct masks the fields tagged as secret of value in obj, its JSON object. When
// forceSecret is true (value is embedded in a tagged field), every field is masked.
// shadowed holds the JSON names of fields of enclosing structs, which win over the
// promoted fields of value with the same name, as encoding/json resolves them.
func redactStruct(value reflect.Value, obj map[string]any, forceSecret bool, shadowed map[string]bool) {
	// Names of the fields declared directly on value, they shadow the promoted ones.
	own := maps.Clone(shadowed)
	if own == nil {
		own = map[string]bool{}
	}
	for field := range value.Type().Fields() {
		if name, explicit, skip := jsonFieldName(field); !skip && field.IsExported() && (explicit || !field.Anonymous || !isStructLike(field.Type)) {
			own[name] = true
		}
	}

	for field, fieldValue := range value.Fields() {
		name, explicit, skip := jsonFieldName(field)
		if skip {
			continue
		}

		// Embedded structs without an explicit JSON name are flattened in the parent object.
		if field.Anonymous && !explicit && isStructLike(field.Type) {
			redactEmbedded(fieldValue, obj, forceSecret || field.Tag.Get(redactTag) == redactTagSecret, own)
			continue
		}

		if !field.IsExported() || shadowed[name] {
			continue
		}

		data, found := obj[name]
		if !found {
			continue
		}

		if forceSecret || field.Tag.Get(redactTag) == redactTagSecret {
			obj[name] = maskSecretData(data)
			continue
		}

		obj[name] = redactData(fieldValue, data)
	}
}

// redactEmbedded handles an embedded struct whose fields are flattened in obj.
func redactEmbedded(value reflect.Value, obj map[string]any, forceSecret bool, shadowed map[string]bool) {
	for value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return
		}
		value = value.Elem()
	}

	redactStruct(value, obj, forceSecret, shadowed)
}

func maskSecretData(data any) any {
	switch v := data.(type) {
	case nil:
		return nil
	case string:
		return RedactedString(v).String()
	default:
		return secretMask
	}
}

func isStructLike(typ reflect.Type) bool {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	return typ.Kind() == reflect.Struct
}

// jsonFieldName returns the key the field has in its parent JSON object, whether that name
// was set explicitly through the `json` tag and whether the field is omitted from JSON.
func jsonFieldName(field reflect.StructField) (name string, explicit bool, skip bool) {
	tag := field.Tag.Get("json")
	if tag == "-" {
		return "", false, true
	}

	name, _, _ = strings.Cut(tag, ",")
	if name == "" {
		return field.Name, false, false
	}

	return name, true, false
}

const (
	// secretMask replaces the hidden part of a secret. It has a fixed length so the
	// redacted output does not reveal the length of the secret.
	secretMask = "***"

	// secretVisibleSuffix is how many trailing characters (runes) are kept visible.
	secretVisibleSuffix = 4

	// secretMinLength is the minimum length in characters (runes) the secret (type prefix
	// excluded) must have for its trailing characters (and type prefix) to be shown, this
	// ensures at least 8 characters of the secret always stay hidden.
	secretMinLength = 12

	// secretMaxPrefixSegments and secretMaxPrefixSegmentLength bound what is
	// recognized as a non-secret type prefix like `sk_live_`, `whsec_` or `ghp_`.
	secretMaxPrefixSegments      = 2
	secretMaxPrefixSegmentLength = 5
)

// RedactedString is a string wrapper that redacts its content when converted to a string,
// useful for logging sensitive data like API keys, tokens or passwords while keeping
// enough visibility to tell secrets apart when debugging.
//
// The String() method prints `***` followed by the last 4 characters of the value, or
// only `***` when the value is shorter than 12 characters. An empty value is printed
// as an empty string so a missing secret stays visible.
//
// Use [RedactedPrefixedString] to also keep the type prefix of known-format API keys.
//
// Example usage:
//
//	apiKey := zapx.RedactedString("sk_live_...")
//	fmt.Println(apiKey) // Output: ***WXYZ
type RedactedString string

func (s RedactedString) String() string {
	return redactSecret(string(s))
}

// RedactedPrefixedString is like [RedactedString] but keeps the type prefix of known-format
// API keys visible, e.g. `sk_live_***WXYZ` for a Stripe live key.
//
// A type prefix is up to 2 segments of 1 to 5 ASCII letters each followed by `_` at the
// start of the value (`sk_live_`, `whsec_`, `ghp_`). The prefix is kept only when at
// least 12 characters remain after it, otherwise the whole value is redacted as with
// [RedactedString]. An empty value is printed as an empty string.
//
// Only use it for API keys with a known prefix format, never for passwords or
// passphrases: a value made of short words joined by `_` (`blue_cat_...`) has its first
// words mistaken for a type prefix and printed in clear.
//
// Example usage:
//
//	apiKey := zapx.RedactedPrefixedString("sk_live_...")
//	fmt.Println(apiKey) // Output: sk_live_***WXYZ
type RedactedPrefixedString string

func (s RedactedPrefixedString) String() string {
	value := string(s)

	prefix, secret := splitSecretPrefix(value)
	if prefix == "" || utf8.RuneCountInString(secret) < secretMinLength {
		return redactSecret(value)
	}

	return prefix + redactSecret(secret)
}

// StringRedacted creates a zap field for logging secret values with redaction, see [RedactedString]
// for the exact redaction rules.
//
// Example:
//
//	logger.Info("API connection", zapx.StringRedacted("api_key", "sk_live_..."))
//	// Logs: {"api_key": "***WXYZ"}
func StringRedacted(name string, value string) zap.Field {
	return zap.String(name, RedactedString(value).String())
}

// StringPrefixedRedacted creates a zap field for logging known-format API keys with redaction
// that keeps their type prefix visible, see [RedactedPrefixedString] for the exact
// redaction rules. Never use it for passwords or passphrases, use [StringRedacted] instead.
//
// Example:
//
//	logger.Info("API connection", zapx.StringPrefixedRedacted("api_key", "sk_live_..."))
//	// Logs: {"api_key": "sk_live_***WXYZ"}
func StringPrefixedRedacted(name string, value string) zap.Field {
	return zap.String(name, RedactedPrefixedString(value).String())
}

func redactSecret(secret string) string {
	if secret == "" {
		return ""
	}

	if utf8.RuneCountInString(secret) < secretMinLength {
		return secretMask
	}

	// Walk back by runes so a multi-byte character is never split, which would produce
	// invalid UTF-8 and partially leak the character before the suffix.
	suffixStart := len(secret)
	for range secretVisibleSuffix {
		_, size := utf8.DecodeLastRuneInString(secret[:suffixStart])
		suffixStart -= size
	}

	return secretMask + secret[suffixStart:]
}

// splitSecretPrefix splits a recognized type prefix (e.g. `sk_live_`) from the secret
// part. When no prefix is recognized, prefix is empty and secret is the whole value.
func splitSecretPrefix(value string) (prefix string, secret string) {
	end := 0
	for range secretMaxPrefixSegments {
		segmentLength := 0
		for end+segmentLength < len(value) && isASCIILetter(value[end+segmentLength]) {
			segmentLength++
		}

		if segmentLength == 0 || segmentLength > secretMaxPrefixSegmentLength {
			break
		}

		if end+segmentLength >= len(value) || value[end+segmentLength] != '_' {
			break
		}

		end += segmentLength + 1
	}

	return value[:end], value[end:]
}

func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// SecretString is an alias of [RedactedString], kept so both vocabularies can be used.
type SecretString = RedactedString

// SecretPrefixedString is an alias of [RedactedPrefixedString].
type SecretPrefixedString = RedactedPrefixedString

// Secret is an alias of [StringRedacted]: it creates a zap field for logging a secret string with
// redaction.
func Secret(name string, value string) zap.Field {
	return StringRedacted(name, value)
}

// SecretPrefixed is an alias of [StringPrefixedRedacted]: it creates a zap field for logging a
// known-format API key with redaction that keeps its type prefix visible. Never use it for
// passwords or passphrases, use [Secret] instead.
func SecretPrefixed(name string, value string) zap.Field {
	return StringPrefixedRedacted(name, value)
}

// Redacted is a shortcut of [StringRedacted], the same way [Secret] is, for code that
// prefers the `Redact*` vocabulary.
func Redacted(name string, value string) zap.Field {
	return StringRedacted(name, value)
}

// RedactedPrefixed is a shortcut of [StringPrefixedRedacted], the same way [SecretPrefixed]
// is. Never use it for passwords or passphrases, use [Redacted] instead.
func RedactedPrefixed(name string, value string) zap.Field {
	return StringPrefixedRedacted(name, value)
}

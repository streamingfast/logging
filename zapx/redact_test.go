package zapx

import (
	"bytes"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// Fake values built at runtime, see fakeBody in secrets_test.go.
var (
	fakeSecret = "fake-" + fakeBody
	fakeMasked = "***WXYZ"
)

type redactBase struct {
	BaseKey string `json:"base_key" redact:"secret"`
}

type redactInner struct {
	Token string `json:"token" redact:"secret"`
	Name  string `json:"name"`
}

type redactConfig struct {
	redactBase

	Endpoint string                 `json:"endpoint"`
	Password string                 `json:"pw" redact:"secret"`
	Plain    string                 `json:"plain"`
	Short    string                 `json:"short" redact:"secret"`
	Empty    string                 `json:"empty" redact:"secret"`
	Port     int                    `json:"port" redact:"secret"`
	Omitted  string                 `json:"-" redact:"secret"`
	NoName   string                 `redact:"secret"`
	Ptr      *string                `json:"ptr" redact:"secret"`
	Inner    redactInner            `json:"inner"`
	InnerPtr *redactInner           `json:"inner_ptr"`
	NilInner *redactInner           `json:"nil_inner"`
	List     []redactInner          `json:"list"`
	ByName   map[string]redactInner `json:"by_name"`
	Any      any                    `json:"any"`
	hidden   string
}

func newRedactConfig() redactConfig {
	return redactConfig{
		redactBase: redactBase{BaseKey: fakeSecret},
		Endpoint:   "localhost:9000",
		Password:   fakeSecret,
		Plain:      "visible",
		Short:      "tiny",
		Port:       1234,
		Omitted:    fakeSecret,
		NoName:     fakeSecret,
		Ptr:        new(fakeSecret),
		Inner:      redactInner{Token: fakeSecret, Name: "inner"},
		InnerPtr:   &redactInner{Token: fakeSecret, Name: "ptr"},
		List:       []redactInner{{Token: fakeSecret, Name: "a"}, {Token: fakeSecret, Name: "b"}},
		ByName:     map[string]redactInner{"x": {Token: fakeSecret, Name: "x"}},
		Any:        &redactInner{Token: fakeSecret},
		hidden:     fakeSecret,
	}
}

func TestRedactedValue(t *testing.T) {
	got := RedactedValue(newRedactConfig())

	raw, err := json.Marshal(got)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), fakeSecret)

	obj, ok := got.(map[string]any)
	require.True(t, ok)

	assert.Equal(t, "localhost:9000", obj["endpoint"])
	assert.Equal(t, "visible", obj["plain"])
	assert.Equal(t, fakeMasked, obj["pw"], "renamed json key")
	assert.Equal(t, fakeMasked, obj["base_key"], "embedded struct is flattened")
	assert.Equal(t, fakeMasked, obj["NoName"], "field without json tag")
	assert.Equal(t, fakeMasked, obj["ptr"], "pointer to string")
	assert.Equal(t, "***", obj["short"], "short secret")
	assert.Equal(t, "", obj["empty"], "empty secret stays empty")
	assert.Equal(t, "***", obj["port"], "non-string secret")
	assert.NotContains(t, obj, "Omitted")
	assert.NotContains(t, obj, "hidden")
	assert.Nil(t, obj["nil_inner"])

	assert.Equal(t, map[string]any{"token": fakeMasked, "name": "inner"}, obj["inner"], "nested struct")
	assert.Equal(t, map[string]any{"token": fakeMasked, "name": "ptr"}, obj["inner_ptr"], "pointer to struct")
	assert.Equal(t, map[string]any{"token": fakeMasked, "name": ""}, obj["any"], "interface holding a pointer")
	assert.Equal(t, []any{
		map[string]any{"token": fakeMasked, "name": "a"},
		map[string]any{"token": fakeMasked, "name": "b"},
	}, obj["list"], "slice")
	assert.Equal(t, map[string]any{
		"x": map[string]any{"token": fakeMasked, "name": "x"},
	}, obj["by_name"], "map")
}

func TestRedactedValue_PointerAndNil(t *testing.T) {
	cfg := newRedactConfig()
	obj, ok := RedactedValue(&cfg).(map[string]any)
	require.True(t, ok)
	assert.Equal(t, fakeMasked, obj["pw"])

	assert.Nil(t, RedactedValue(nil))
	assert.Nil(t, RedactedValue((*redactConfig)(nil)))
}

func TestRedactedValue_DoesNotMutateInput(t *testing.T) {
	cfg := newRedactConfig()
	RedactedValue(&cfg)

	assert.Equal(t, fakeSecret, cfg.Password)
	assert.Equal(t, fakeSecret, *cfg.Ptr)
	assert.Equal(t, fakeSecret, cfg.ByName["x"].Token)
}

type panicMarshaler struct{}

func (panicMarshaler) MarshalJSON() ([]byte, error) { panic("boom") }

type errMarshaler struct{}

func (errMarshaler) MarshalJSON() ([]byte, error) { return nil, errors.New("nope") }

func TestRedactedValue_Unserializable(t *testing.T) {
	assert.Equal(t, redactUnserializable, RedactedValue(make(chan int)))
	assert.Equal(t, redactUnserializable, RedactedValue(errMarshaler{}))
	assert.Equal(t, redactUnserializable, RedactedValue(panicMarshaler{}))
}

func TestReflectRedacted_Observer(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)

	logger.Info("starting", ReflectRedacted("config", newRedactConfig()))

	entries := logs.All()
	require.Len(t, entries, 1)

	// Use the real JSON encoder to prove what would be written out.
	encoded, err := json.Marshal(entries[0].ContextMap())
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), fakeSecret)
	assert.Contains(t, string(encoded), fakeMasked)
}

func TestReflectRedacted_JSONEncoderOutput(t *testing.T) {
	var out bytes.Buffer
	cfg := zap.NewProductionEncoderConfig()
	cfg.TimeKey = ""

	logger := zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(cfg), zapcore.AddSync(&out), zap.InfoLevel))
	logger.Info("starting", ReflectRedacted("config", newRedactConfig()))

	assert.NotContains(t, out.String(), fakeSecret)
	assert.Contains(t, out.String(), `"pw":"`+fakeMasked+`"`)
}

// countingValue counts how many times it is JSON marshaled, i.e. how many times
// RedactedValue ran on it.
type countingValue struct {
	calls *atomic.Int32
	Key   string `json:"key" redact:"secret"`
}

func (c countingValue) MarshalJSON() ([]byte, error) {
	c.calls.Add(1)
	return json.Marshal(struct {
		Key string `json:"key"`
	}{c.Key})
}

func newJSONLogger(out *bytes.Buffer, level zapcore.Level) *zap.Logger {
	cfg := zap.NewProductionEncoderConfig()
	cfg.TimeKey = ""

	return zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(cfg), zapcore.AddSync(out), level))
}

func TestReflectRedacted_LazyWhenLevelDisabled(t *testing.T) {
	var out bytes.Buffer
	logger := newJSONLogger(&out, zap.InfoLevel)

	calls := &atomic.Int32{}
	logger.Debug("skipped", ReflectRedacted("config", countingValue{calls: calls, Key: fakeSecret}))

	assert.Zero(t, calls.Load(), "redaction must not run for a disabled level")
	assert.Empty(t, out.String())

	logger.Info("shown", ReflectRedacted("config", countingValue{calls: calls, Key: fakeSecret}))

	assert.Positive(t, calls.Load(), "redaction must run when the entry is encoded")
	assert.NotContains(t, out.String(), fakeSecret)
	assert.Contains(t, out.String(), `"config":"***"`, "custom marshaler holding secrets is masked entirely")
}

func TestReflectRedacted_ReadAtEncodeTime(t *testing.T) {
	var out bytes.Buffer
	logger := newJSONLogger(&out, zap.InfoLevel)

	cfg := newRedactConfig()
	field := ReflectRedacted("config", &cfg)
	cfg.Plain = "changed"
	logger.Info("starting", field)

	assert.Contains(t, out.String(), `"plain":"changed"`)
	assert.NotContains(t, out.String(), fakeSecret)
}

func TestReflectRedacted_MatchesEagerOutput(t *testing.T) {
	values := map[string]any{
		"config": newRedactConfig(),
		"html":   map[string]string{"k": "<a&b>"},
		"nil":    nil,
		"scalar": 42,
		"bad":    make(chan int),
	}

	for name, value := range values {
		t.Run(name, func(t *testing.T) {
			var lazy, eager bytes.Buffer
			newJSONLogger(&lazy, zap.InfoLevel).Info("msg", ReflectRedacted("v", value))
			newJSONLogger(&eager, zap.InfoLevel).Info("msg", zap.Reflect("v", RedactedValue(value)))

			assert.Equal(t, eager.String(), lazy.String())
			assert.NotContains(t, lazy.String(), fakeSecret)
		})
	}
}

func TestReflectRedacted_ConsoleEncoder(t *testing.T) {
	var lazy, eager bytes.Buffer
	cfg := zap.NewProductionEncoderConfig()
	cfg.TimeKey = ""

	newLogger := func(out *bytes.Buffer) *zap.Logger {
		return zap.New(zapcore.NewCore(zapcore.NewConsoleEncoder(cfg), zapcore.AddSync(out), zap.InfoLevel))
	}

	newLogger(&lazy).Info("msg", ReflectRedacted("config", newRedactConfig()))
	newLogger(&eager).Info("msg", zap.Reflect("config", RedactedValue(newRedactConfig())))

	assert.Equal(t, eager.String(), lazy.String())
	assert.NotContains(t, lazy.String(), fakeSecret)
}

func TestRedactAliases(t *testing.T) {
	key := "sk_live_" + fakeBody

	assert.Equal(t, Secret("k", key), StringRedacted("k", key))
	assert.Equal(t, SecretPrefixed("k", key), StringPrefixedRedacted("k", key))
	assert.Equal(t, Secret("k", key), Redacted("k", key))
	assert.Equal(t, SecretPrefixed("k", key), RedactedPrefixed("k", key))
	assert.Equal(t, "***WXYZ", RedactedString(key).String())
	assert.Equal(t, "sk_live_***WXYZ", RedactedPrefixedString(key).String())
}

type redactCreds struct {
	User string `json:"user"`
	Pass string `json:"pass"`
}

type redactTaggedEmbed struct {
	redactCreds `redact:"secret"`

	Host string `json:"host"`
}

func TestRedactedValue_TaggedEmbeddedStruct(t *testing.T) {
	obj, ok := RedactedValue(redactTaggedEmbed{
		redactCreds: redactCreds{User: fakeSecret, Pass: fakeSecret},
		Host:        "localhost",
	}).(map[string]any)
	require.True(t, ok)

	assert.Equal(t, map[string]any{"user": fakeMasked, "pass": fakeMasked, "host": "localhost"}, obj)
}

func TestRedactedValue_NonStringMapKeys(t *testing.T) {
	got := RedactedValue(map[int]redactInner{7: {Token: fakeSecret, Name: "n"}})

	assert.Equal(t, map[string]any{"7": map[string]any{"token": fakeMasked, "name": "n"}}, got)
}

func TestRedactedValue_KeepsLargeIntegers(t *testing.T) {
	type counters struct {
		Big int64 `json:"big"`
	}

	raw, err := json.Marshal(RedactedValue(counters{Big: 1234567890123456789}))
	require.NoError(t, err)
	assert.JSONEq(t, `{"big":1234567890123456789}`, string(raw))
}

type redactCustom struct {
	Token string `json:"token" redact:"secret"`
}

func (c redactCustom) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]string{"renamed": c.Token})
}

type redactCustomPlain struct {
	Name string `json:"name"`
}

func (c redactCustomPlain) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]string{"custom": c.Name})
}

func TestRedactedValue_CustomMarshaler(t *testing.T) {
	type holder struct {
		Secretive redactCustom      `json:"secretive"`
		InSlice   []*redactCustom   `json:"in_slice"`
		Plain     redactCustomPlain `json:"plain"`
	}

	got := RedactedValue(holder{
		Secretive: redactCustom{Token: fakeSecret},
		InSlice:   []*redactCustom{{Token: fakeSecret}},
		Plain:     redactCustomPlain{Name: "n"},
	})

	assert.Equal(t, map[string]any{
		"secretive": "***",
		"in_slice":  []any{"***"},
		"plain":     map[string]any{"custom": "n"},
	}, got)
}

type redactShadowEmbed struct {
	Key string `json:"key" redact:"secret"`
}

type redactShadowOuter struct {
	redactShadowEmbed

	Key string `json:"key"`
}

func TestRedactedValue_ShadowedPromotedField(t *testing.T) {
	got := RedactedValue(redactShadowOuter{
		redactShadowEmbed: redactShadowEmbed{Key: fakeSecret},
		Key:               "outer-visible",
	})

	// The outer field wins in JSON and is not tagged, the embedded tag must not apply to it.
	assert.Equal(t, map[string]any{"key": "outer-visible"}, got)
}

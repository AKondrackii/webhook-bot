package config

import (
	"errors"
	"fmt"
	htmltemplate "html/template"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"text/template"
	"time"
	_ "time/tzdata"

	"go.yaml.in/yaml/v3"
)

const DefaultTemplate = `{{.Source}} / {{.Event}}
Route: {{.Route}}
Received: {{formatDate .Timestamp "UTC"}}
Request: {{.RequestID}}`
const SourceHeader = "X-Webhook-Source"
const DateLayout = "02.01.2006 15:04:05 MST"

type Config struct {
	HTTP     HTTP              `yaml:"http"`
	Telegram Telegram          `yaml:"telegram"`
	LogLevel string            `yaml:"log_level"`
	Sources  map[string]Source `yaml:"sources"`
	Routes   []Route           `yaml:"routes"`
	Dedup    Dedup             `yaml:"dedup"`
}

type HTTP struct {
	Listen          string        `yaml:"listen"`
	MaxBodyBytes    int64         `yaml:"max_body_bytes"`
	MaxConcurrent   int           `yaml:"max_concurrent"`
	ReadTimeout     time.Duration `yaml:"read_timeout"`
	DeliveryTimeout time.Duration `yaml:"delivery_timeout"`
	ShutdownTimeout time.Duration `yaml:"shutdown_timeout"`
}

type Telegram struct {
	TokenEnv       string        `yaml:"token_env"`
	Token          string        `yaml:"-"`
	Admins         []ID          `yaml:"admins"`
	AttemptTimeout time.Duration `yaml:"attempt_timeout"`
	MaxAttempts    int           `yaml:"max_attempts"`
	InitialDelay   time.Duration `yaml:"initial_delay"`
	MaxDelay       time.Duration `yaml:"max_delay"`
	Lifecycle      *Lifecycle    `yaml:"lifecycle"`
}

type Lifecycle struct {
	Destinations []Destination  `yaml:"destinations"`
	Timezone     string         `yaml:"timezone"`
	Location     *time.Location `yaml:"-"`
}

type Dedup struct {
	TTL        time.Duration `yaml:"ttl"`
	MaxEntries int           `yaml:"max_entries"`
}

type Source struct {
	Auth    Auth      `yaml:"auth"`
	Event   Selector  `yaml:"event"`
	EventID *Selector `yaml:"event_id"`
}

type Auth struct {
	Mode      string  `yaml:"mode"`
	Header    string  `yaml:"header"`
	SecretEnv string  `yaml:"secret_env"`
	Secret    string  `yaml:"-"`
	Algorithm string  `yaml:"algorithm"`
	Encoding  string  `yaml:"encoding"`
	Prefix    *string `yaml:"prefix"`
}

// Exactly one of Header or JSONPath must be set. JSON paths are dotted object keys.
type Selector struct {
	Header   string `yaml:"header"`
	JSONPath string `yaml:"json_path"`
}

type Route struct {
	Name         string                                     `yaml:"name"`
	Source       string                                     `yaml:"source"`
	Event        string                                     `yaml:"event"`
	Fallback     bool                                       `yaml:"fallback"`
	Enabled      *bool                                      `yaml:"enabled"`
	Destinations []Destination                              `yaml:"destinations"`
	Template     string                                     `yaml:"template"`
	ParseMode    string                                     `yaml:"parse_mode"`
	Compiled     interface{ Execute(io.Writer, any) error } `yaml:"-"`
}

func (r Route) Active() bool { return r.Enabled == nil || *r.Enabled }

// ID accepts only an integral YAML scalar, preserving large Telegram IDs.
type ID int64

func (id *ID) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode || node.Tag != "!!int" {
		return errors.New("Telegram ID must be an unquoted YAML integer")
	}
	return node.Decode((*int64)(id))
}

type Destination struct {
	ChatID  ID `yaml:"chat_id" json:"chat_id"`
	TopicID ID `yaml:"topic_id" json:"message_thread_id,omitempty"`
}

var (
	namePattern   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)
	headerPattern = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")
	envPattern    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	tokenPattern  = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]+$`)
)

func defaults() Config {
	return Config{
		HTTP: HTTP{Listen: "127.0.0.1:8080", MaxBodyBytes: 1 << 20, MaxConcurrent: 16,
			ReadTimeout: 10 * time.Second, DeliveryTimeout: 25 * time.Second, ShutdownTimeout: 40 * time.Second},
		Telegram: Telegram{TokenEnv: "TELEGRAM_BOT_TOKEN", AttemptTimeout: 5 * time.Second,
			MaxAttempts: 3, InitialDelay: 500 * time.Millisecond, MaxDelay: 5 * time.Second},
		LogLevel: "INFO",
		Dedup:    Dedup{TTL: 24 * time.Hour, MaxEntries: 10000},
	}
}

func Load(path string) (*Config, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return Decode(file, os.Getenv)
}

func Decode(reader io.Reader, getenv func(string) string) (*Config, error) {
	cfg := defaults()
	decoder := yaml.NewDecoder(reader)
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("config YAML: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("config must contain exactly one YAML document")
	}
	if err := cfg.validate(getenv); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) validate(getenv func(string) string) error {
	if listen := getenv("WEBHOOK_BOT_LISTEN"); listen != "" {
		c.HTTP.Listen = listen
	}
	_, port, err := net.SplitHostPort(c.HTTP.Listen)
	p, perr := strconv.Atoi(port)
	if err != nil || perr != nil || p < 1 || p > 65535 {
		return errors.New("http.listen must be host:port with a port from 1 to 65535")
	}
	h := c.HTTP
	if h.MaxBodyBytes < 1 || h.MaxBodyBytes > 16<<20 || h.MaxConcurrent < 1 || h.MaxConcurrent > 256 {
		return errors.New("http.max_body_bytes must be 1..16777216 and max_concurrent 1..256")
	}
	if h.ReadTimeout <= 0 || h.ReadTimeout > time.Minute || h.DeliveryTimeout <= 0 || h.DeliveryTimeout > 5*time.Minute ||
		h.ShutdownTimeout < h.ReadTimeout+h.DeliveryTimeout || h.ShutdownTimeout > 10*time.Minute {
		return errors.New("http timeouts: read 0..1m, delivery 0..5m, shutdown >= read + delivery and <= 10m")
	}
	t := &c.Telegram
	if !envPattern.MatchString(t.TokenEnv) {
		return errors.New("telegram.token_env must be an environment variable name")
	}
	t.Token = getenv(t.TokenEnv)
	if !tokenPattern.MatchString(t.Token) {
		return fmt.Errorf("telegram token in %s is missing or malformed", t.TokenEnv)
	}
	if t.AttemptTimeout <= 0 || t.AttemptTimeout > h.DeliveryTimeout || t.MaxAttempts < 1 || t.MaxAttempts > 10 ||
		t.InitialDelay <= 0 || t.MaxDelay < t.InitialDelay || t.MaxDelay > h.DeliveryTimeout {
		return errors.New("telegram retry settings invalid: require 1..10 attempts, positive timeout/delays, initial_delay <= max_delay <= delivery_timeout")
	}
	admins := map[ID]bool{}
	for _, id := range t.Admins {
		if id <= 0 || id >= 1<<52 || admins[id] {
			return errors.New("telegram.admins must contain unique positive numeric user IDs (< 2^52)")
		}
		admins[id] = true
	}
	if lifecycle := t.Lifecycle; lifecycle != nil {
		if err := validateDestinations(lifecycle.Destinations); err != nil {
			return fmt.Errorf("telegram.lifecycle: %w", err)
		}
		if lifecycle.Timezone == "" {
			lifecycle.Timezone = "UTC"
		}
		location, err := time.LoadLocation(lifecycle.Timezone)
		if err != nil {
			return fmt.Errorf("telegram.lifecycle.timezone: %w", err)
		}
		lifecycle.Location = location
	}
	switch strings.ToUpper(c.LogLevel) {
	case "DEBUG", "INFO", "WARN", "ERROR":
	default:
		return errors.New("log_level must be DEBUG, INFO, WARN or ERROR")
	}
	if c.Dedup.TTL <= 0 || c.Dedup.TTL > 30*24*time.Hour || c.Dedup.MaxEntries < 1 || c.Dedup.MaxEntries > 100000 {
		return errors.New("dedup.ttl must be positive and <= 720h, max_entries 1..100000")
	}
	if len(c.Sources) == 0 {
		return errors.New("at least one source is required")
	}
	secrets := map[string]string{}
	for name, source := range c.Sources {
		if !namePattern.MatchString(name) {
			return fmt.Errorf("invalid source name %q", name)
		}
		if err := source.Auth.validate(getenv); err != nil {
			return fmt.Errorf("source %s auth: %w", name, err)
		}
		if other, ok := secrets[source.Auth.Secret]; ok {
			return fmt.Errorf("sources %s and %s must have separate secrets", other, name)
		}
		secrets[source.Auth.Secret] = name
		if err := source.Event.validate(source.Auth.Header); err != nil {
			return fmt.Errorf("source %s event: %w", name, err)
		}
		if source.EventID != nil {
			if err := source.EventID.validate(source.Auth.Header); err != nil {
				return fmt.Errorf("source %s event_id: %w", name, err)
			}
		}
		c.Sources[name] = source
	}
	return c.validateRoutes()
}

func (a *Auth) validate(getenv func(string) string) error {
	if !headerPattern.MatchString(a.Header) || !envPattern.MatchString(a.SecretEnv) {
		return errors.New("header and secret_env must be valid names")
	}
	if strings.EqualFold(a.Header, SourceHeader) {
		return fmt.Errorf("%s is reserved for source selection", SourceHeader)
	}
	a.Secret = getenv(a.SecretEnv)
	if strings.TrimSpace(a.Secret) == "" {
		return fmt.Errorf("environment variable %s is missing or empty", a.SecretEnv)
	}
	switch a.Mode {
	case "token":
		if a.Algorithm != "" || a.Encoding != "" || a.Prefix != nil {
			return errors.New("algorithm, encoding and prefix require hmac mode")
		}
		if strings.TrimSpace(a.Secret) != a.Secret || strings.ContainsAny(a.Secret, "\r\n") {
			return errors.New("token secret must be a valid header value")
		}
	case "hmac":
		if a.Algorithm == "" {
			a.Algorithm = "sha256"
		}
		if a.Encoding == "" {
			a.Encoding = "hex"
		}
		switch a.Algorithm {
		case "sha1", "sha256", "sha384", "sha512":
		default:
			return errors.New("unsupported HMAC algorithm")
		}
		if a.Encoding != "hex" && a.Encoding != "base64" {
			return errors.New("encoding must be hex or base64")
		}
		if a.Prefix == nil {
			prefix := a.Algorithm + "="
			a.Prefix = &prefix
		}
		if strings.ContainsAny(*a.Prefix, "\r\n") {
			return errors.New("invalid signature prefix")
		}
	default:
		return errors.New("mode must be token or hmac")
	}
	return nil
}

func (s Selector) validate(authHeader string) error {
	if (s.Header == "") == (s.JSONPath == "") {
		return errors.New("set exactly one of header or json_path")
	}
	if s.Header != "" && (!headerPattern.MatchString(s.Header) || strings.EqualFold(s.Header, authHeader)) {
		return errors.New("invalid selector header or selector references authentication header")
	}
	if s.JSONPath != "" {
		for _, part := range strings.Split(s.JSONPath, ".") {
			if part == "" {
				return errors.New("json_path must contain nonempty dotted object keys")
			}
		}
	}
	return nil
}

func (c *Config) validateRoutes() error {
	names := map[string]bool{}
	matches := map[[2]string]bool{}
	active := 0
	for i := range c.Routes {
		r := &c.Routes[i]
		where := fmt.Sprintf("route %q", r.Name)
		if !namePattern.MatchString(r.Name) || names[r.Name] {
			return fmt.Errorf("%s: invalid or duplicate name", where)
		}
		names[r.Name] = true
		if _, ok := c.Sources[r.Source]; !ok {
			return fmt.Errorf("%s: unknown source %q", where, r.Source)
		}
		if r.Fallback == (r.Event != "") || len(r.Event) > 256 {
			return fmt.Errorf("%s: set event (1..256 bytes) or fallback: true", where)
		}
		if err := validateDestinations(r.Destinations); err != nil {
			return fmt.Errorf("%s: %w", where, err)
		}
		if r.Template == "" {
			r.Template = DefaultTemplate
		}
		if len(r.Template) > 16384 {
			return fmt.Errorf("%s: template too large", where)
		}
		funcs := template.FuncMap{"formatDate": formatDate}
		var err error
		switch r.ParseMode = strings.ToUpper(r.ParseMode); r.ParseMode {
		case "":
			r.Compiled, err = template.New(r.Name).Funcs(funcs).Option("missingkey=error").Parse(r.Template)
		case "HTML":
			r.Compiled, err = htmltemplate.New(r.Name).Funcs(funcs).Option("missingkey=error").Parse(r.Template)
		default:
			return fmt.Errorf("%s: parse_mode must be HTML or empty", where)
		}
		if err != nil {
			return fmt.Errorf("%s: template: %w", where, err)
		}
		if r.Active() {
			if !strings.Contains(r.Event, "*") {
				key := [2]string{r.Source, r.Event}
				if matches[key] {
					return fmt.Errorf("%s: overlapping enabled route for same source/event or fallback", where)
				}
				matches[key] = true
			}
			active++
		}
	}
	if active == 0 {
		return errors.New("at least one enabled route is required")
	}
	return nil
}

func validateDestinations(destinations []Destination) error {
	if len(destinations) == 0 || len(destinations) > 32 {
		return errors.New("require 1..32 destinations")
	}
	seen := map[Destination]bool{}
	for _, d := range destinations {
		if d.ChatID == 0 || d.ChatID <= -(1<<52) || d.ChatID >= 1<<52 || d.TopicID < 0 || d.TopicID > 2147483647 {
			return errors.New("invalid numeric chat_id or topic_id")
		}
		if seen[d] {
			return errors.New("duplicate destination")
		}
		seen[d] = true
	}
	return nil
}

func formatDate(timestamp, timezone string) (string, error) {
	t, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil {
		return "", err
	}
	location, err := time.LoadLocation(timezone)
	if err != nil {
		return "", err
	}
	return t.In(location).Format(DateLayout), nil
}

func (c *Config) Route(source, event string) *Route {
	var wildcard, fallback *Route
	for i := range c.Routes {
		r := &c.Routes[i]
		if !r.Active() || r.Source != source {
			continue
		}
		if r.Fallback {
			fallback = r
		} else if strings.Contains(r.Event, "*") {
			if wildcard == nil && matchWildcard(r.Event, event) {
				wildcard = r
			}
		} else if r.Event == event {
			return r
		}
	}
	if wildcard != nil {
		return wildcard
	}
	return fallback
}

// matchWildcard matches a whole event using only '*' as a wildcard.
func matchWildcard(pattern, event string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == event
	}
	remaining, ok := strings.CutPrefix(event, parts[0])
	if !ok {
		return false
	}
	remaining, ok = strings.CutSuffix(remaining, parts[len(parts)-1])
	if !ok {
		return false
	}
	for _, part := range parts[1 : len(parts)-1] {
		_, remaining, ok = strings.Cut(remaining, part)
		if !ok {
			return false
		}
	}
	return true
}

package suggest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Environment variables of the suggest endpoint. It is off unless EnvBaseURL
// and EnvModel are set.
const (
	EnvBaseURL    = "SUGGEST_LLM_BASE_URL"
	EnvAPIKeyFile = "SUGGEST_LLM_API_KEY_FILE" // pragma: allowlist secret
	EnvModel      = "SUGGEST_LLM_MODEL"
	EnvTimeout    = "SUGGEST_TIMEOUT"
)

// DefaultTimeout bounds one suggestion, all model calls together.
const DefaultTimeout = 30 * time.Second

const (
	maxAnswerTokens = 4000
	maxAnswerBytes  = 1 << 20
)

// Errors of a suggestion; the details are wrapped and never contain what
// the model or the caller wrote.
var (
	// ErrUnavailable: the endpoint cannot be reached or refuses the call.
	ErrUnavailable = errors.New("language model unavailable")
	// ErrBusy: a rate limit or budget is used up (429).
	ErrBusy = errors.New("language model rate limit or budget reached")
	// ErrBadAnswer: the answer does not follow the schema.
	ErrBadAnswer = errors.New("language model gave no usable answer")
)

// Config is one OpenAI-compatible endpoint. Several providers, fallbacks and
// budgets are the job of a gateway behind it (LiteLLM).
type Config struct {
	BaseURL string
	// APIKeyFile is read on every call, so a rotated Secret needs no restart.
	// Empty: no Authorization header.
	APIKeyFile string
	Model      string
	Timeout    time.Duration
}

// LoadConfig reads the configuration from the environment.
func LoadConfig() (Config, error) {
	c := Config{
		BaseURL:    strings.TrimRight(strings.TrimSpace(os.Getenv(EnvBaseURL)), "/"),
		APIKeyFile: strings.TrimSpace(os.Getenv(EnvAPIKeyFile)),
		Model:      strings.TrimSpace(os.Getenv(EnvModel)),
		Timeout:    DefaultTimeout,
	}
	if v := strings.TrimSpace(os.Getenv(EnvTimeout)); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("%s: want a positive duration such as 30s, got %q", EnvTimeout, v)
		}
		c.Timeout = d
	}
	return c, nil
}

// Suggester turns an intent into a suggestion.
type Suggester struct {
	cfg  Config
	http *http.Client
}

// New returns nil without an error when cfg configures nothing, and an error
// when it is incomplete. A key file that cannot be read is not an error here:
// see CheckKey.
func New(cfg Config) (*Suggester, error) {
	if cfg.BaseURL == "" && cfg.Model == "" && cfg.APIKeyFile == "" {
		return nil, nil
	}
	if cfg.BaseURL == "" || cfg.Model == "" {
		return nil, fmt.Errorf("%s and %s are both required", EnvBaseURL, EnvModel)
	}
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%s: want an http(s) URL", EnvBaseURL)
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	return &Suggester{cfg: cfg, http: &http.Client{}}, nil
}

// CheckKey says why the key cannot be read now, if so. It is a warning at
// startup, not a reason to stop: on a fresh cluster the Secret may arrive only
// after this service is ready, and ordering must not wait for suggestions.
// Every call reads the file again.
func (s *Suggester) CheckKey() error {
	_, err := s.apiKey()
	return err
}

// Config returns the configuration in use.
func (s *Suggester) Config() Config { return s.cfg }

func (s *Suggester) apiKey() (string, error) {
	if s.cfg.APIKeyFile == "" {
		return "", nil
	}
	b, err := os.ReadFile(s.cfg.APIKeyFile)
	if err != nil {
		return "", fmt.Errorf("%s: %w", EnvAPIKeyFile, err)
	}
	key := strings.TrimSpace(string(b))
	if key == "" {
		return "", fmt.Errorf("%s: %s is empty", EnvAPIKeyFile, s.cfg.APIKeyFile)
	}
	return key, nil
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ask sends one chat completion and decodes the answer into out, which must
// match it exactly (unknown fields are an error). It returns the model the
// endpoint says has answered.
func (s *Suggester) ask(ctx context.Context, system, user string, out interface{}) (string, error) {
	body, err := json.Marshal(map[string]interface{}{
		"model":           s.cfg.Model,
		"messages":        []message{{"system", system}, {"user", user}},
		"temperature":     0,
		"max_tokens":      maxAnswerTokens,
		"response_format": map[string]string{"type": "json_object"},
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/json")
	key, err := s.apiKey()
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return "", ErrBusy
	case resp.StatusCode != http.StatusOK:
		// the body may repeat the request: status only
		return "", fmt.Errorf("%w: status %d", ErrUnavailable, resp.StatusCode)
	}
	var completion struct {
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string  `json:"finish_reason"`
			Message      message `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &completion); err != nil || len(completion.Choices) == 0 {
		return "", fmt.Errorf("%w: not a chat completion", ErrBadAnswer)
	}
	choice := completion.Choices[0]
	if choice.FinishReason == "length" {
		return "", fmt.Errorf("%w: cut off after %d tokens", ErrBadAnswer, maxAnswerTokens)
	}
	dec := json.NewDecoder(strings.NewReader(unfence(choice.Message.Content)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return "", fmt.Errorf("%w: not the JSON asked for", ErrBadAnswer)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("%w: text after the JSON", ErrBadAnswer)
	}
	return completion.Model, nil
}

// unfence removes a Markdown code fence around the whole answer, which some
// models add even in JSON mode.
func unfence(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "```") || !strings.HasSuffix(s, "```") {
		return s
	}
	first, rest, ok := strings.Cut(s, "\n")
	if !ok || (first != "```" && first != "```json") {
		return s
	}
	return strings.TrimSuffix(rest, "```")
}

package suggest_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
	"github.com/stuttgart-things/claim-machinery-api/internal/suggest"
	"github.com/stuttgart-things/claim-machinery-api/internal/suggest/suggesttest"
)

// vm is a template like xr-native-vm's.
func vm() *claimtemplate.ClaimTemplate {
	return &claimtemplate.ClaimTemplate{
		Metadata: claimtemplate.ClaimTemplateMetadata{Name: "vm", Title: "VM", Tags: []string{"proxmox"}},
		Spec: claimtemplate.ClaimTemplateSpec{
			Source: "oci://example/vm",
			Parameters: []claimtemplate.Parameter{
				{Name: "name", Type: "string", Required: true, Default: "demo", Pattern: "^[a-z][a-z0-9-]*$"},
				{Name: "use_case", Type: "string", Default: "baseos", Enum: []string{"baseos", "kind", "dev"}},
				{Name: "os", Type: "string", Default: "ubuntu26", Enum: []string{"ubuntu26", "rocky10"}, ShowWhen: map[string][]string{"use_case": {"baseos"}}},
				{Name: "kind_workers", Type: "integer", ShowWhen: map[string][]string{"use_case": {"kind"}}},
				{Name: "features", Type: "array", Multiselect: true, Enum: []string{"go", "docker"}, ShowWhen: map[string][]string{"use_case": {"dev"}}},
				{Name: "backup", Type: "boolean", Default: false},
				{Name: "size", Type: "string", Default: "medium", Enum: []string{"small", "medium", "large"},
					EnumWhen: map[string]map[string][]string{"use_case": {"dev": {"large"}}}},
				{Name: "zone", Type: "string", Required: true, Default: "a", Enum: []string{"a", "b"}},
				{Name: "lab", Type: "string", Default: "fixed-lab", Fixed: true},
				{Name: "owner", Type: "string", Required: true, Identity: claimtemplate.IdentityOwner, Description: "owner-doc"},
				{Name: "requested_by", Type: "string", Hidden: true, Identity: claimtemplate.IdentityUser},
				{Name: "source_path", Type: "string", Description: "source-path-doc"},
				{Name: "platform", Type: "string", Hidden: true, Required: true, Default: "hidden-default"},
				{Name: "address", Type: "string", ValueFrom: &claimtemplate.ValueFromSpec{Function: "ip"}},
			},
		},
	}
}

func bucket() *claimtemplate.ClaimTemplate {
	return &claimtemplate.ClaimTemplate{
		Metadata: claimtemplate.ClaimTemplateMetadata{Name: "bucket"},
		Spec:     claimtemplate.ClaimTemplateSpec{Parameters: []claimtemplate.Parameter{{Name: "name", Type: "string", Required: true}}},
	}
}

func run(t *testing.T, llm *suggesttest.LLM, intent string, c ...*claimtemplate.ClaimTemplate) (*suggest.Suggestion, error) {
	t.Helper()
	return llm.Suggester(t, 5*time.Second).Suggest(context.Background(), intent, c)
}

func TestSuggestChoosesAndFills(t *testing.T) {
	llm := suggesttest.New(t,
		`{"template":"vm","alternatives":[],"questions":["ignored, nothing is ambiguous"]}`,
		"```json\n"+`{"parameters":[
			{"name":"use_case","value":"baseos","source":"assumed","quote":"","why":"no tools\nasked for"},
			{"name":"size","value":"small","source":"said","quote":"Small","why":"x"},
			{"name":"os","value":"ubuntu26","source":"said","quote":"Debian","why":"ubuntu is asked for"},
			{"name":"backup","value":true,"source":"assumed","quote":"","why":"y"}
		],"notCovered":["two weeks","a pony"],"questions":["What should the VM be called?"]}`+"\n```")
	got, err := run(t, llm, "a small  Ubuntu VM for two weeks", bucket(), vm())
	require.NoError(t, err)
	assert.Equal(t, "vm", got.Template)
	assert.Equal(t, map[string]interface{}{"use_case": "baseos", "size": "small", "os": "ubuntu26", "backup": true}, got.Parameters)
	assert.Equal(t, suggest.Provenance{Source: "said", Why: "Small"}, got.Provenance["size"])
	assert.Equal(t, suggest.Provenance{Source: "assumed", Why: "no tools asked for"}, got.Provenance["use_case"])
	assert.Equal(t, suggest.Provenance{Source: "assumed", Why: "ubuntu is asked for"}, got.Provenance["os"], "a quote that is not in the intent is no quote")
	assert.Equal(t, []string{"name"}, got.Missing, "required free text, although it has a default; not zone, whose default is a real choice; never owner or hidden ones")
	assert.Equal(t, []string{"What should the VM be called?"}, got.Questions)
	assert.Empty(t, got.Alternatives)
	assert.Equal(t, []string{"two weeks"}, got.NotCovered, "only what the intent says")
	assert.Equal(t, "answered-by", got.Model)

	reqs := llm.Requests()
	require.Len(t, reqs, 2)
	assert.Equal(t, "Bearer test-key", reqs[0].Auth)
	assert.Equal(t, "chat-quality", reqs[0].Model)
	assert.Contains(t, reqs[0].User, `"proxmox"`)
	assert.NotContains(t, reqs[0].User, "use_case", "the choice sees no parameters")
	for _, secret := range []string{"owner", "requested_by", "source_path", "source-path-doc", "platform", "hidden-default", "fixed-lab", "address", "oci://"} { // pragma: allowlist secret
		assert.NotContains(t, reqs[1].User, secret)
	}
}

func TestSuggestDropsWhatIsNotAllowed(t *testing.T) {
	value := func(name string, v interface{}) string {
		b, _ := json.Marshal(map[string]interface{}{"name": name, "value": v, "source": "assumed", "quote": "", "why": "w"})
		return string(b)
	}
	for _, tc := range []struct {
		name    string
		values  []string
		want    map[string]interface{}
		missing []string
	}{
		{"outside enum", []string{value("name", "web"), value("size", "huge")}, map[string]interface{}{"name": "web"}, []string{"size"}},
		{"pattern", []string{value("name", "Web 1")}, map[string]interface{}{}, []string{"name"}},
		{"wrong type", []string{value("name", "web"), value("backup", "maybe")}, map[string]interface{}{"name": "web"}, []string{"backup"}},
		{"enumWhen", []string{value("name", "web"), value("use_case", "dev"), value("size", "small")}, map[string]interface{}{"name": "web", "use_case": "dev"}, []string{"size"}},
		{"enumWhen refuses the default", []string{value("name", "web"), value("use_case", "dev"), value("features", []string{"go"})},
			map[string]interface{}{"name": "web", "use_case": "dev", "features": []string{"go"}}, []string{"size"}},
		{"inactive", []string{value("name", "web"), value("kind_workers", 3)}, map[string]interface{}{"name": "web"}, []string{}},
		{"active number", []string{value("name", "web"), value("use_case", "kind"), value("kind_workers", 3), value("os", "rocky10")},
			map[string]interface{}{"name": "web", "use_case": "kind", "kind_workers": json.Number("3")}, []string{}},
		{"rejected controller", []string{value("name", "web"), value("use_case", "gaming"), value("os", "rocky10")}, map[string]interface{}{"name": "web", "os": "rocky10"}, []string{"use_case"}},
		{"not the model's", []string{value("name", "web"), value("owner", "group:default/x"), value("requested_by", "user:default/x"), value("platform", "x"),
			value("source_path", "x"), value("lab", "x"), value("address", "10.0.0.1"), value("invented", "x")}, map[string]interface{}{"name": "web"}, []string{}},
		{"blank", []string{value("name", " "), value("size", nil)}, map[string]interface{}{}, []string{"name"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			llm := suggesttest.New(t, `{"parameters":[`+strings.Join(tc.values, ",")+`],"questions":["q"]}`)
			got, err := run(t, llm, "x", vm())
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Parameters)
			assert.Equal(t, tc.missing, got.Missing)
			assert.Len(t, got.Provenance, len(got.Parameters))
			for name := range got.Parameters {
				assert.Contains(t, got.Provenance, name)
			}
			if len(tc.missing) == 0 {
				assert.Empty(t, got.Questions, "nothing to ask")
			}
			assert.Len(t, llm.Requests(), 1, "one candidate: nothing to choose")
		})
	}
}

func TestSuggestNoneFitsAndAmbiguous(t *testing.T) {
	got, err := run(t, suggesttest.New(t, `{"template":"","alternatives":["vm","nope"],"questions":["What do you need?"]}`), "coffee", bucket(), vm())
	require.NoError(t, err)
	assert.Equal(t, "", got.Template)
	assert.Equal(t, []string{"vm"}, got.Alternatives, "only templates on offer")
	assert.Equal(t, []string{"What do you need?"}, got.Questions)
	b, _ := json.Marshal(got)
	assert.Contains(t, string(b), `"parameters":{},"provenance":{},"missing":[]`)

	got, err = run(t, suggesttest.New(t, `{"template":"vm","alternatives":[{"name":"bucket","quote":"storage"},{"name":"vm","quote":"web"}],"questions":["VM or bucket?"]}`,
		`{"parameters":[{"name":"name","value":"web","source":"said","quote":"web","why":""}],"questions":[]}`), "storage for web", bucket(), vm())
	require.NoError(t, err)
	assert.Equal(t, []string{"bucket"}, got.Alternatives)
	assert.Equal(t, []string{"VM or bucket?"}, got.Questions)
}

// An alternative needs words of the intent that speak for it and not for the
// chosen template; without one there is nothing to ask either.
func TestSuggestAlternativeNeedsAReason(t *testing.T) {
	for name, alt := range map[string]string{
		"no quote":          `{"name":"bucket"}`,
		"bare name":         `"bucket"`,
		"not in the intent": `{"name":"bucket","quote":"storage"}`,
		"fits the chosen":   `{"name":"bucket","quote":"VM"}`,
		"became a value":    `{"name":"bucket","quote":"small VM"}`,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := run(t, suggesttest.New(t, `{"template":"vm","alternatives":[`+alt+`],"questions":["VM or bucket?"]}`,
				`{"parameters":[{"name":"name","value":"web","source":"said","quote":"web","why":""},{"name":"size","value":"small","source":"said","quote":"small","why":""}],"questions":[]}`), "a small VM called web", bucket(), vm())
			require.NoError(t, err)
			assert.Equal(t, "vm", got.Template)
			assert.Empty(t, got.Alternatives)
			assert.Empty(t, got.Questions)
		})
	}
}

// What the chosen template has no parameter for may be a value of another one,
// which is then offered (#214): as whole words, and only what the caller may
// order.
func TestSuggestAlternativeForWhatIsNotCovered(t *testing.T) {
	sandbox := bucket()
	sandbox.Metadata.Name = "sandbox"
	lettered := bucket()
	lettered.Spec.Parameters = append(lettered.Spec.Parameters, claimtemplate.Parameter{Name: "plan", Type: "string", Enum: []string{"A", "B"}})
	narrowed := vm()
	for i := range narrowed.Spec.Parameters {
		if narrowed.Spec.Parameters[i].Name == "features" {
			narrowed.Spec.Parameters[i].Enum = []string{"go"}
		}
	}
	for _, tc := range []struct {
		name, quote string
		other       *claimtemplate.ClaimTemplate
		want        []string
	}{
		{"value of another", "with Docker", vm(), []string{"vm"}},
		{"no value anywhere", "for two weeks", vm(), []string{}},
		{"part of a word", "dockerized", vm(), []string{}},
		{"not for this caller", "with Docker", narrowed, []string{}},
		{"single character", "plan B", lettered, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := run(t, suggesttest.New(t, `{"template":"sandbox","alternatives":[],"questions":[]}`,
				`{"parameters":[{"name":"name","value":"web","source":"said","quote":"web","why":""}],"notCovered":["`+tc.quote+`"],"questions":[]}`),
				"web "+tc.quote, sandbox, tc.other)
			require.NoError(t, err)
			assert.Equal(t, "sandbox", got.Template)
			assert.Equal(t, tc.want, got.Alternatives)
			assert.Equal(t, []string{tc.quote}, got.NotCovered, "still said back")
			assert.Empty(t, got.Questions)
		})
	}
}

func TestSuggestBadAnswers(t *testing.T) {
	for name, answer := range map[string]string{
		"prose":             `I would take the vm template.`,
		"text after":        `{"template":"vm"} hope this helps`,
		"unknown field":     `{"template":"vm","confidence":1}`,
		"wrong type":        `{"template":["vm"]}`,
		"no template":       `{"alternatives":[]}`,
		"template invented": `{"template":"platform-only"}`,
		"empty":             ``,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := run(t, suggesttest.New(t, answer), "private words", bucket(), vm())
			require.ErrorIs(t, err, suggest.ErrBadAnswer)
			assert.NotContains(t, err.Error(), "private words")
			assert.NotContains(t, err.Error(), "platform-only")
		})
	}
	for name, answer := range map[string]string{
		"no parameters": `{"questions":[]}`,
		"no source":     `{"parameters":[{"name":"size","value":"small"}]}`,
		"twice":         `{"parameters":[{"name":"size","value":"small","source":"assumed"},{"name":"size","value":"large","source":"assumed"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := run(t, suggesttest.New(t, answer), "x", vm())
			require.ErrorIs(t, err, suggest.ErrBadAnswer)
		})
	}
	llm := suggesttest.New(t, `{"parameters":[]}`)
	llm.FinishReason = "length"
	_, err := run(t, llm, "x", vm())
	require.ErrorIs(t, err, suggest.ErrBadAnswer)
}

func TestSuggestEndpointErrors(t *testing.T) {
	llm := suggesttest.New(t)
	llm.Status = 429
	_, err := run(t, llm, "x", vm())
	require.ErrorIs(t, err, suggest.ErrBusy)

	llm.Status = 401
	_, err = run(t, llm, "x", vm())
	require.ErrorIs(t, err, suggest.ErrUnavailable)
	assert.NotContains(t, err.Error(), "upstream detail")

	slow := suggesttest.New(t, `{"parameters":[]}`)
	slow.Delay = 2 * time.Second
	_, err = slow.Suggester(t, 50*time.Millisecond).Suggest(context.Background(), "x", []*claimtemplate.ClaimTemplate{vm()})
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestConfig(t *testing.T) {
	for _, k := range []string{suggest.EnvBaseURL, suggest.EnvAPIKeyFile, suggest.EnvModel, suggest.EnvTimeout} {
		t.Setenv(k, "")
	}
	c, err := suggest.LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, 30*time.Second, c.Timeout)
	s, err := suggest.New(c)
	require.NoError(t, err)
	assert.Nil(t, s, "off by default")

	t.Setenv(suggest.EnvBaseURL, "http://llm:4000/v1/")
	c, err = suggest.LoadConfig()
	require.NoError(t, err)
	_, err = suggest.New(c)
	require.ErrorContains(t, err, suggest.EnvModel)

	t.Setenv(suggest.EnvModel, "chat-quality")
	c, err = suggest.LoadConfig()
	require.NoError(t, err)
	s, err = suggest.New(c)
	require.NoError(t, err)
	assert.Equal(t, "http://llm:4000/v1", s.Config().BaseURL)

	c.APIKeyFile, c.BaseURL = "", "llm:4000"
	_, err = suggest.New(c)
	require.Error(t, err)

	t.Setenv(suggest.EnvTimeout, "30")
	_, err = suggest.LoadConfig()
	require.ErrorContains(t, err, suggest.EnvTimeout)
}

// On a fresh cluster the Secret may arrive after the service started: that is
// no reason not to start, and the key works without a restart.
func TestKeyArrivesLater(t *testing.T) {
	llm := suggesttest.New(t, `{"parameters":[]}`)
	file := filepath.Join(t.TempDir(), "api-key")
	s, err := suggest.New(suggest.Config{BaseURL: llm.BaseURL(), Model: "chat-quality", APIKeyFile: file})
	require.NoError(t, err)
	require.ErrorContains(t, s.CheckKey(), suggest.EnvAPIKeyFile)

	_, err = s.Suggest(context.Background(), "a vm", []*claimtemplate.ClaimTemplate{vm()})
	require.ErrorIs(t, err, suggest.ErrUnavailable)
	assert.Empty(t, llm.Requests(), "nothing is sent without the key")

	require.NoError(t, os.WriteFile(file, []byte("late-key\n"), 0o600))
	require.NoError(t, s.CheckKey())
	_, err = s.Suggest(context.Background(), "a vm", []*claimtemplate.ClaimTemplate{vm()})
	require.NoError(t, err)
	assert.Equal(t, "Bearer late-key", llm.Requests()[0].Auth)
}

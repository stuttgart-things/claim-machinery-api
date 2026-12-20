package claimtemplate

import (
	"fmt"
	"log"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

func LoadClaimTemplate(path string) (*ClaimTemplate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, fmt.Errorf("empty template file: %s", path)
	}

	var tmpl ClaimTemplate
	if err := yaml.Unmarshal(data, &tmpl); err != nil {
		return nil, err
	}

	if tmpl.Metadata.Name == "" {
		return nil, fmt.Errorf("template missing metadata.name in %s", path)
	}

	// A profile that widens the template (#154), an incomplete spec.xr,
	// a spec.usage or spec.platformUsage that does not check (#198, #200)
	// or a changeable parameter that may not be (CheckChangeable) makes it
	// invalid: refused, in the log and in /health (Invalid).
	problems := tmpl.CheckProfiles()
	if p := tmpl.CheckXR(); p != "" {
		problems = append(problems, p)
	}
	if p := tmpl.CheckUsage(); p != "" {
		problems = append(problems, p)
	}
	problems = append(problems, tmpl.CheckChangeable()...)
	if len(problems) > 0 {
		why := strings.Join(problems, "; ")
		recordInvalid(tmpl.Metadata.Name, why)
		return nil, fmt.Errorf("template %s: invalid: %s", tmpl.Metadata.Name, why)
	}
	recordInvalid(tmpl.Metadata.Name, "")

	// Broken conditions (#135) are logged, not refused: an unknown
	// parameter in showWhen simply never matches.
	for _, problem := range tmpl.CheckConditions() {
		log.Printf("⚠️  template %s: %s", tmpl.Metadata.Name, problem)
	}

	return &tmpl, nil
}

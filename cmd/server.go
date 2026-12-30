package cmd

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"
	"github.com/stuttgart-things/claim-machinery-api/internal/api"
	"github.com/stuttgart-things/claim-machinery-api/internal/app"
	"github.com/stuttgart-things/claim-machinery-api/internal/auth"
	"github.com/stuttgart-things/claim-machinery-api/internal/claimtemplate"
	"github.com/stuttgart-things/claim-machinery-api/internal/dispatch"
	"github.com/stuttgart-things/claim-machinery-api/internal/functions"
	"github.com/stuttgart-things/claim-machinery-api/internal/notify"
	"github.com/stuttgart-things/claim-machinery-api/internal/suggest"
)

var serverCmd = &cobra.Command{
	Use:   "server",
	Short: "Start the API server",
	Long:  `Start the HTTP API server for template rendering.`,
	RunE:  runServer,
}

func init() {
	rootCmd.AddCommand(serverCmd)
}

func runServer(cmd *cobra.Command, args []string) error {
	fmt.Println(logo)
	fmt.Println(renderVersionBadge(Version, Commit, Date))

	// --- Environment variables ---------------------------------------------------
	printSection("🔧 Environment")
	envVars := []struct {
		name, desc, fallback string
	}{
		{"PORT", "HTTP server port", "8080"},
		{"BASE_PATH", "Prefix of UI/docs/API behind sthings-portal", "-"},
		{"TEMPLATES_DIR", "Local template directory", "-"},
		{"TEMPLATE_PROFILE_PATH", "Profile YAML path", "-"},
		{"ENABLE_TEMPLATES_DIR", "Enable template dir loading", "false"},
		{"RELOAD_INTERVAL", "Profile auto-reload interval", "2m"},
		{"DEBUG", "Enable debug logging", "off"},
		{"LOG_FORMAT", "Log format (json/text)", "text"},
		{"ENABLE_HOMERUN", "Enable homerun notifications", "off"},
		{"HOMERUN_URL", "Omni-pitcher base URL", "-"},
		{"HOMERUN_AUTH_TOKEN", "Bearer token for pitcher", "-"},
		{"ENABLE_TEST_ROUTES", "Enable test endpoints", "off"},
		{auth.EnvIssuer, "OIDC issuer; set = order needs a JWT", "- (off)"},
		{auth.EnvAudience, "Accepted token audiences (comma list)", "-"},
		{auth.EnvCAFile, "PEM bundle trusted for the issuer", "-"},
		{auth.EnvOrderRoles, "Roles allowed to order (comma list)", "- (any)"},
		{auth.EnvRolesClaim, "Claim holding the roles", auth.ZitadelRolesClaim},
		{auth.EnvTrustForwardedUser, "UI order trusts sthings-portal's X-Forwarded-User", "false"},
		{auth.EnvAdminRoles, "Roles that may order any template for any owner", "-"},
		{auth.EnvRoleGroups, "Role -> Backstage group (role=group:default/x,...)", "Backstage defaults"},
		{auth.EnvServiceCallers, "Token subjects of order services (may set service params)", "-"},
		{auth.EnvTemplatesWithoutOrderRoles, "Who may order templates without orderRoles (any/admin)", auth.WithoutOrderRolesAny},
		{auth.EnvRequireRoleCoverage, "Refuse non-admin callers no role profile applies to", "false"},
		{dispatch.EnvAppID, "GitHub App ID for order as PR (with order auth)", "- (off)"},
		{dispatch.EnvInstallationID, "GitHub App installation ID", "-"},
		{dispatch.EnvPrivateKeyFile, "GitHub App private key (PEM file)", "-"},
		{dispatch.EnvRepo, "GitOps repository the order workflow runs in", dispatch.DefaultRepo},
		{dispatch.EnvWorkflow, "Order workflow file", dispatch.DefaultWorkflow},
		{dispatch.EnvRef, "Branch the order workflow runs on", dispatch.DefaultRef},
		{dispatch.EnvAPIURL, "GitHub REST API", dispatch.DefaultAPIURL},
	}
	printEnvTable(envVars)

	// Resolve enableTemplatesDir from flag or env var
	if !enableTemplatesDir {
		if v := os.Getenv("ENABLE_TEMPLATES_DIR"); v == "true" {
			enableTemplatesDir = true
		}
	}

	// Load templates directory (flag > env > default)
	if templatesDir == "" {
		templatesDir = os.Getenv("TEMPLATES_DIR")
	}
	if templatesDir == "" {
		templatesDir = filepath.Join(
			"internal",
			"claimtemplate",
			"testdata",
		)
	}

	// Optionally load additional templates from YAML profile(s).
	// TEMPLATE_PROFILE_PATH supports colon-separated multiple paths.
	if profilePath == "" {
		profilePath = os.Getenv("TEMPLATE_PROFILE_PATH")
	}
	if profilePath == "" {
		profilePath = "tests/profile.yaml"
	}

	// --- Endpoints ---------------------------------------------------------------
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	printSection("🌐 Endpoints")
	printEndpoint("GET ", "/health", "Health check")
	printEndpoint("GET ", "/api/v1/claim-templates", "List templates")
	printEndpoint("GET ", "/api/v1/claim-templates/{name}", "Get template details")
	printEndpoint("POST", "/api/v1/claim-templates/{name}/order", "Render template")
	basePath, err := api.ParseBasePath(os.Getenv("BASE_PATH"))
	if err != nil {
		log.Fatalf("invalid BASE_PATH: %v", err)
	}
	printEndpoint("GET ", basePath+"/ui/", "Web UI")

	// --- Configuration -----------------------------------------------------------
	printSection("⚙️  Configuration")
	if enableTemplatesDir {
		printKV("templates-dir", templatesDir)
	}
	profilePaths := app.SplitProfilePaths(profilePath)
	for i, p := range profilePaths {
		printKV(fmt.Sprintf("profile[%d]", i), p)
	}

	// --- Load templates ----------------------------------------------------------
	var dirTemplates []*claimtemplate.ClaimTemplate
	if enableTemplatesDir {
		var err error
		dirTemplates, err = app.LoadAllTemplates(templatesDir)
		if err != nil {
			log.Fatalf("failed to load templates from dir: %v", err)
		}
	}

	var server *api.Server
	importSources := make(map[string]string) // template name -> import path
	// remembers per remote template entry the last good content and error,
	// shared by the start-up load and the reloads (#167)
	loader := app.NewProfileLoader()

	if len(profilePaths) == 0 {
		server, err = api.NewServerWithTemplates(dirTemplates)
		for _, t := range dirTemplates {
			importSources[t.Metadata.Name] = templatesDir
		}
	} else {
		ml, err2 := loadMergedTemplates(loader, true, enableTemplatesDir, templatesDir, profilePath)
		switch {
		case err2 == nil:
			importSources = ml.sources
			server, err = api.NewServerWithTemplates(ml.templates)
			if err == nil {
				server.SetFunctions(ml.reg)
				server.SetMissingTemplates(ml.missing)
				server.SetStaleTemplates(ml.stale)
				server.SetWithheldTemplates(ml.withheld)
			}
		case !anyRemote(profilePaths):
			// Local profiles only: a failure is a config error, not a blip.
			log.Fatalf("failed to load templates from profiles: %v", err2)
		default:
			// A remote profile could not be fetched (e.g. DNS not up yet after a
			// CNI restart). Start without it, report not-ready on /ready, and
			// keep retrying in the background instead of exiting into a crash
			// loop (#107). The catalog stays empty meanwhile, also without
			// the templates dir: the profile may pin some of its templates
			// with deployment profiles (#180), which are not known yet.
			log.Printf("⚠️  failed to load templates from profiles: %v (starting with an empty catalog, retrying in background)", err2)
			server, err = api.NewServerWithTemplates(nil)
			if err == nil {
				server.SetProfilesPending(true)
			}
		}
	}
	if err == nil {
		server.SetImportSources(importSources)
	}
	if err != nil {
		log.Fatalf("failed to create server: %v", err)
	}
	if basePath != "" {
		server.SetBasePath(basePath)
		printKV("base-path", basePath)
	}

	// --- Templates summary -------------------------------------------------------
	tplSources := server.TemplateSources()
	printSection(fmt.Sprintf("📦 Templates (%d loaded)", len(tplSources)))
	printTemplateTable(tplSources)
	server.LogTemplatesWithDeploymentProfiles()

	// --- Notifications -----------------------------------------------------------
	homerunCfg := notify.LoadHomerunConfig()
	server.SetHomerunConfig(homerunCfg)
	printSection("🔔 Notifications")
	if homerunCfg.Enabled {
		printKV("homerun", fmt.Sprintf("✅ enabled (%s)", homerunCfg.URL))
	} else {
		printKV("homerun", "⏸️  disabled")
	}

	// --- Order auth --------------------------------------------------------------
	authCfg, err := auth.LoadConfig()
	if err != nil {
		log.Fatalf("invalid auth config: %v", err)
	}
	authenticator, err := auth.New(authCfg)
	if err != nil {
		log.Fatalf("invalid auth config: %v", err)
	}
	printSection("🔐 Order auth")
	if authenticator == nil {
		printKV("order", "⏸️  open (AUTH_OIDC_ISSUER not set)")
		if authCfg.TrustForwardedUser || len(authCfg.OrderRoles) > 0 || authCfg.ListRequiresToken || authCfg.WithoutOrderRolesAdminOnly() || authCfg.RequireRoleCoverage {
			log.Printf("[auth] %s / %s / %s / %s / %s have no effect without %s", auth.EnvTrustForwardedUser, auth.EnvOrderRoles, auth.EnvListRequiresToken, auth.EnvTemplatesWithoutOrderRoles, auth.EnvRequireRoleCoverage, auth.EnvIssuer)
		}
	} else {
		server.SetAuth(authenticator)
		printKV("order", fmt.Sprintf("✅ bearer JWT of %s", authCfg.Issuer))
		printKV("audience", strings.Join(authCfg.Audiences, ", "))
		if len(authCfg.OrderRoles) > 0 {
			printKV("roles", strings.Join(authCfg.OrderRoles, ", "))
		} else {
			printKV("roles", "any valid token")
		}
		if len(authCfg.AdminRoles) > 0 {
			printKV("admin roles", strings.Join(authCfg.AdminRoles, ", "))
		}
		if len(authCfg.ServiceCallers) > 0 {
			printKV("service callers", strings.Join(authCfg.ServiceCallers, ", "))
		}
		if authCfg.ListRequiresToken {
			printKV("templates", "🔒 read with a token only ("+auth.EnvListRequiresToken+")")
		} else {
			printKV("templates", "full view without a token, effective view with one")
		}
		if authCfg.TrustForwardedUser {
			printKV("ui order", "✅ trusts X-Forwarded-User (sthings-portal)")
		} else {
			printKV("ui order", "bearer token only")
		}
		if authCfg.WithoutOrderRolesAdminOnly() {
			printKV("no orderRoles", "🔒 admins only ("+auth.EnvTemplatesWithoutOrderRoles+"=admin)")
		} else {
			printKV("no orderRoles", "any valid token ("+auth.EnvTemplatesWithoutOrderRoles+"=any)")
		}
		if authCfg.RequireRoleCoverage {
			printKV("role coverage", "🔒 required: no role profile = no order ("+auth.EnvRequireRoleCoverage+")")
		} else {
			printKV("role coverage", "off: no role profile = full template ("+auth.EnvRequireRoleCoverage+"=false)")
		}
		server.LogTemplatesWithoutOrderRoles()
		server.LogUncoveredOrderRoles()
		// Discover early for the log; a failure is retried on the first order.
		go func() {
			if _, err := authenticator.Discover(); err != nil {
				log.Printf("[auth] discovery of %s failed (retried on order): %v", authCfg.Issuer, err)
			}
		}()
	}

	// --- Order as PR (#131) -------------------------------------------------------
	dispatchCfg := dispatch.LoadConfig()
	dispatcher, err := dispatch.New(dispatchCfg)
	if err != nil {
		log.Fatalf("invalid order-as-PR config: %v", err)
	}
	printSection("🔀 Order as PR")
	switch {
	case dispatcher == nil:
		printKV("order-pr", "⏸️  off (GITHUB_DISPATCH_* not set)")
	case authenticator == nil:
		printKV("order-pr", "⏸️  off: needs order auth (AUTH_OIDC_ISSUER) for requested_by")
		log.Printf("[order-pr] GITHUB_DISPATCH_* has no effect without %s", auth.EnvIssuer)
	default:
		server.SetDispatch(dispatcher)
		c := dispatcher.Config()
		printKV("order-pr", fmt.Sprintf("✅ %s in %s@%s (App %s)", c.Workflow, c.Repo, c.Ref, c.AppID))
	}

	// --- Suggest (#146) -----------------------------------------------------------
	suggestCfg, err := suggest.LoadConfig()
	if err != nil {
		log.Fatalf("invalid suggest config: %v", err)
	}
	suggester, err := suggest.New(suggestCfg)
	if err != nil {
		log.Fatalf("invalid suggest config: %v", err)
	}
	printSection("💡 Suggest")
	if suggester == nil {
		printKV("suggest", "⏸️  off (SUGGEST_LLM_* not set)")
	} else {
		server.SetSuggester(suggester)
		c := suggester.Config()
		printKV("suggest", fmt.Sprintf("✅ %s at %s (timeout %s)", c.Model, c.BaseURL, c.Timeout))
		if err := suggester.CheckKey(); err != nil {
			log.Printf("[suggest] no key yet, suggestions fail until it is there: %v", err)
		}
		if authenticator == nil {
			log.Printf("[suggest] order auth is off: anyone who reaches the API can use the language model")
		}
	}

	// --- Auto-reload ------------------------------------------------------------
	pollInterval := resolveReloadInterval()
	printSection("🔄 Auto-Reload")
	if len(profilePaths) > 0 && pollInterval > 0 {
		printKV("profile watch", fmt.Sprintf("✅ enabled (every %s, %d profiles)", pollInterval, len(profilePaths)))
	} else if len(profilePaths) > 0 {
		printKV("profile watch", "⏸️  disabled (interval set to 0)")
	} else {
		printKV("profile watch", "⏸️  disabled (no profile configured)")
	}

	// --- Start server ------------------------------------------------------------
	fmt.Println()
	fmt.Printf("  🚀 Server listening on :%s\n\n", port)

	stopCh := make(chan struct{})
	go func() {
		backoff := time.Second
		const maxBackoff = 30 * time.Second
		for {
			if err := server.Start(); err != nil {
				if err.Error() == "http: Server closed" {
					return
				}
				log.Printf("Server error: %v (restarting in %s)", err, backoff)
				select {
				case <-stopCh:
					return
				case <-time.After(backoff):
				}
				backoff *= 2
				if backoff > maxBackoff {
					backoff = maxBackoff
				}
				continue
			}
			return
		}
	}()

	// Load pending profiles in the background, then start the config
	// auto-reload watcher for profile changes.
	go func() {
		if server.ProfilesPending() && !retryProfileLoad(stopCh, server, loader, enableTemplatesDir, templatesDir, profilePath, initialRetryBackoff, maxRetryBackoff) {
			return
		}
		if len(profilePaths) > 0 && pollInterval > 0 {
			watchProfilesForReload(stopCh, server, loader, profilePath, enableTemplatesDir, templatesDir, pollInterval)
		}
	}()

	// Wait for interrupt signal
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	sig := <-sigChan
	fmt.Printf("\n[server] received signal: %v, shutting down...\n", sig)

	// Signal watcher and restart loop to stop
	close(stopCh)

	// Graceful shutdown with timeout
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := server.Stop(ctx); err != nil {
		log.Printf("[server] shutdown error: %v", err)
	}

	fmt.Println("[server] stopped")
	return nil
}

// resolveReloadInterval returns the reload interval from flag, env, or default (2m).
// Returns 0 to disable auto-reload.
func resolveReloadInterval() time.Duration {
	raw := reloadInterval
	if raw == "" {
		raw = os.Getenv("RELOAD_INTERVAL")
	}
	if raw == "" {
		return 2 * time.Minute
	}
	if raw == "0" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		log.Printf("[auto-reload] invalid interval %q, using default 2m", raw)
		return 2 * time.Minute
	}
	return d
}

// Backoff of the background profile load when the start-up load failed.
const (
	initialRetryBackoff = 2 * time.Second
	maxRetryBackoff     = 30 * time.Second
)

// anyRemote reports whether one of the profile paths is an HTTP(S) URL.
func anyRemote(paths []string) bool {
	for _, p := range paths {
		if strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") {
			return true
		}
	}
	return false
}

// retryProfileLoad loads the profiles with exponential backoff until it
// succeeds or stopCh closes, swaps the result into the server and clears its
// pending state. It returns false when stopped before a load succeeded.
func retryProfileLoad(stopCh <-chan struct{}, server *api.Server, loader *app.ProfileLoader, enableTemplatesDir bool, templatesDir, profilePath string, backoff, maxBackoff time.Duration) bool {
	for attempt := 1; ; attempt++ {
		select {
		case <-stopCh:
			return false
		case <-time.After(backoff):
		}
		ml, err := loadMergedTemplates(loader, true, enableTemplatesDir, templatesDir, profilePath)
		if err != nil {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
			log.Printf("[profiles] load attempt %d failed: %v (next in %s)", attempt, err, backoff)
			continue
		}
		ml.apply(server)
		server.SetProfilesPending(false)
		server.LogTemplatesWithoutOrderRoles()
		server.LogUncoveredOrderRoles()
		server.LogTemplatesWithDeploymentProfiles()
		printSection(fmt.Sprintf("📦 Templates (%d loaded after %d retries)", len(ml.templates), attempt))
		printTemplateTable(server.TemplateSources())
		return true
	}
}

// watchProfilesForReload periodically checks all profiles for changes and
// reloads templates into the running server when a change is detected.
// Supports both local file paths and remote HTTP/HTTPS URLs.
//
// Without a change, a catch-up pass runs while remote template entries failed
// and are due (loader.Due, #167): the starting hash may already cover a
// template that was never loaded. It fetches only those entries; every
// template loaded before stays as it is, so a 429 on a healthy template
// cannot drop it. A final error (404, ...) is fetched again only after a
// capped backoff (app.FinalRetryBackoff), a transient one on the next tick.
func watchProfilesForReload(stopCh <-chan struct{}, server *api.Server, loader *app.ProfileLoader, profilePath string, enableTemplatesDir bool, templatesDir string, pollInterval time.Duration) {
	paths := app.SplitProfilePaths(profilePath)

	// Build initial hash map for all profiles
	lastHashes := make(map[string]string, len(paths))
	for _, p := range paths {
		lastHashes[p], _ = profileHash(p)
	}
	previousNames := server.TemplateNames()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			// new hashes are taken over only after a successful reload, so a
			// change whose reload failed (e.g. a 429 on the profile) is
			// detected and reloaded again on the next tick
			changed := false
			newHashes := make(map[string]string)
			for _, p := range paths {
				currentHash, ok := profileHash(p)
				if !ok {
					// A transient failure (429, 5xx, network): treat it as "no
					// change" rather than reloading on every blip. A final
					// status of a template entry is part of the hash instead,
					// see profileHash.
					continue
				}
				if currentHash != lastHashes[p] {
					newHashes[p] = currentHash
					changed = true
				}
			}
			var due []string
			if !changed {
				if due = loader.Due(); len(due) == 0 {
					continue
				}
			}
			if changed {
				log.Printf("[auto-reload] profile change detected, reloading...")
			} else {
				log.Printf("[auto-reload] fetching %d failed template(s) again: %s", len(due), strings.Join(due, ", "))
			}

			ml, err := loadMergedTemplates(loader, changed, enableTemplatesDir, templatesDir, profilePath)
			if err != nil {
				log.Printf("[auto-reload] reload failed: %v (keeping previous)", err)
				continue
			}
			for p, h := range newHashes {
				lastHashes[p] = h
			}

			ml.apply(server)
			server.LogTemplatesWithoutOrderRoles()
			server.LogUncoveredOrderRoles()
			server.LogTemplatesWithDeploymentProfiles()
			templates := ml.templates
			for e, st := range ml.stale {
				log.Printf("[auto-reload] template %s (%s) served from its last good content: %s", st.Template, e, st.Error)
			}
			for e, why := range ml.missing {
				log.Printf("[auto-reload] template %s still missing: %s", e, why)
			}

			// Build new name set for diff
			newNames := make([]string, 0, len(templates))
			for _, t := range templates {
				newNames = append(newNames, t.Metadata.Name)
			}
			sort.Strings(newNames)

			// Compute added / removed
			oldSet := make(map[string]bool, len(previousNames))
			for _, n := range previousNames {
				oldSet[n] = true
			}
			newSet := make(map[string]bool, len(newNames))
			for _, n := range newNames {
				newSet[n] = true
			}

			var added, removed []string
			for _, n := range newNames {
				if !oldSet[n] {
					added = append(added, n)
				}
			}
			for _, n := range previousNames {
				if !newSet[n] {
					removed = append(removed, n)
				}
			}

			// Styled reload summary
			printSection(fmt.Sprintf("🔄 Auto-Reload (%d templates)", len(templates)))
			for _, n := range added {
				fmt.Printf("  │ %s %s\n", lipgloss.NewStyle().Foreground(lipgloss.Color("#00ff00")).Render("+"), n)
			}
			for _, n := range removed {
				fmt.Printf("  │ %s %s\n", lipgloss.NewStyle().Foreground(lipgloss.Color("#ff0000")).Render("−"), n)
			}
			if len(added) == 0 && len(removed) == 0 {
				fmt.Println(dimStyle.Render("  │ templates unchanged (profile content updated)"))
			}
			printTemplateTable(server.TemplateSources())

			previousNames = newNames
		}
	}
}

// mergedLoad is one load of the templates dir and the profiles, merged.
type mergedLoad struct {
	templates []*claimtemplate.ClaimTemplate
	reg       *functions.Registry
	// sources is template name => import path (file or URL)
	sources map[string]string
	// missing are the profile template entries that could not be fetched or
	// loaded (entry => error), stale the ones served from their last good
	// content, withheld the templates not served because of deployment
	// profiles (#180)
	missing  map[string]string
	stale    map[string]app.StaleTemplate
	withheld map[string]app.WithheldTemplate
}

// apply swaps the load into a running server.
func (ml mergedLoad) apply(server *api.Server) {
	server.UpdateTemplatesAndFunctions(ml.templates, ml.reg)
	server.SetImportSources(ml.sources)
	server.SetMissingTemplates(ml.missing)
	server.SetStaleTemplates(ml.stale)
	server.SetWithheldTemplates(ml.withheld)
}

// loadMergedTemplates loads and merges templates from directory and multiple profiles,
// replicating the startup merge logic (see mergedLoad).
// full fetches every remote template entry; otherwise only
// the failed ones that are due (see app.ProfileLoader).
func loadMergedTemplates(loader *app.ProfileLoader, full bool, enableTemplatesDir bool, templatesDir, profilePath string) (mergedLoad, error) {
	var dirTemplates []*claimtemplate.ClaimTemplate
	if enableTemplatesDir {
		var err error
		dirTemplates, err = app.LoadAllTemplates(templatesDir)
		if err != nil {
			return mergedLoad{}, fmt.Errorf("load templates from dir: %w", err)
		}
	}

	profileResults, err := loader.LoadMultipleProfiles(profilePath, full)
	if err != nil {
		return mergedLoad{}, fmt.Errorf("load templates from profiles: %w", err)
	}

	profileTemplates, mergedReg, profileSources, err := app.MergeProfileResults(profileResults)
	if err != nil {
		return mergedLoad{}, fmt.Errorf("merge profiles: %w", err)
	}

	merged := make(map[string]*claimtemplate.ClaimTemplate)
	importSources := make(map[string]string)
	for _, t := range dirTemplates {
		merged[t.Metadata.Name] = t
		importSources[t.Metadata.Name] = templatesDir
	}
	// profile copies override dir copies; a copy with deployment profiles
	// is never replaced by one without (#180, app.MergeTemplate)
	for _, t := range profileTemplates {
		if taken, _ := app.MergeTemplate(merged, t); !taken {
			continue
		}
		if src, ok := profileSources[t.Metadata.Name]; ok {
			importSources[t.Metadata.Name] = src
		}
	}

	all := make([]*claimtemplate.ClaimTemplate, 0, len(merged))
	for _, t := range merged {
		all = append(all, t)
	}
	// what the profiles refused for their deployment profiles (#180) is
	// served from no source: the templates dir or another profile would
	// serve it without the profiles meant to narrow it
	result, withheld := app.FilterRefused(all, profileResults)
	names := make([]string, 0, len(withheld))
	for n := range withheld {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		log.Printf("⚠️  template %s not served (%s): %s", n, withheld[n].Reason, withheld[n].Detail)
		delete(importSources, n)
	}
	return mergedLoad{
		templates: result,
		reg:       mergedReg,
		sources:   importSources,
		missing:   app.MissingTemplates(profileResults),
		stale:     app.StaleTemplates(profileResults),
		withheld:  withheld,
	}, nil
}

// profileHash returns a SHA-256 hex digest over a profile and every template
// it lists, so editing a referenced template triggers a reload just like
// editing the profile itself.
//
// A remote template entry that answers a final status (404, 403, ...) is
// hashed as that status ("state:status:404"): the hash still changes when another entry or the profile
// changes, and when the entry goes away or comes back, so the full reload
// removes or loads it (#167). ok is false when the profile itself could not
// be read, a local entry is unreadable, or a remote entry failed
// transiently (429, 5xx, network): that tick
// counts as "no change", so a rate limit cannot cause a reload loop.
func profileHash(path string) (string, bool) {
	ph := sourceHash(path)
	if ph == "" || strings.HasPrefix(ph, finalStatePrefix) {
		return "", false
	}
	entries, err := app.ProfileTemplateEntries(path)
	if err != nil {
		return "", false
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "profile=%s\n", ph)
	for _, e := range entries {
		eh := sourceHash(e)
		if eh == "" {
			return "", false
		}
		_, _ = fmt.Fprintf(h, "%s=%s\n", e, eh)
	}
	return fmt.Sprintf("%x", h.Sum(nil)), true
}

// finalStatePrefix marks a sourceHash value that is a final state rather
// than a content digest.
const finalStatePrefix = "state:"

// hashUserAgent is the User-Agent of the change check's fetches.
const hashUserAgent = "claim-machinery-api (reload change check)"

// sourceHash returns the SHA-256 hex digest of a local file or remote URL,
// "state:status:<code>" for a URL answering a final status, and "" on any
// other error.
func sourceHash(path string) string {
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return remoteHash(path)
	}
	return fileHash(path)
}

// fileHash returns the SHA-256 hex digest of a local file, or empty string on error.
func fileHash(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// remoteHash fetches a URL and returns the SHA-256 hex digest of the response
// body, "state:status:<code>" for a final status, or empty string on a
// transient error.
func remoteHash(url string) string {
	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", hashUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("Failed to fetch %s for hash check: %v", url, err)
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		log.Printf("%s returned status %s during hash check", url, resp.Status)
		if app.TransientStatus(resp.StatusCode) {
			return ""
		}
		return fmt.Sprintf("%sstatus:%d", finalStatePrefix, resp.StatusCode)
	}
	h := sha256.New()
	if _, err := io.Copy(h, resp.Body); err != nil {
		return ""
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

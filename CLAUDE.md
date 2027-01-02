# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

Claim Machinery API is a Go REST API and interactive CLI for managing Crossplane claim templates. It discovers ClaimTemplate YAML definitions (from local directories and remote URLs), exposes them via a REST API, and renders them through KCL (a configuration language). The project belongs to the stuttgart-things organization.

## Build & Development Commands

**Run locally:**
```bash
go run main.go                                           # Start API server (default, port 8080)
go run main.go server                                    # Start API server (explicit)
go run main.go render                                    # Start interactive TUI for template rendering
go run main.go --templates-dir internal/claimtemplate/testdata --template-profile-path tests/profile.yaml
```

**Tests:**
```bash
go test ./...                                            # Run all tests
go test -v ./internal/claimtemplate/...                   # Run tests for a specific package
go test -run TestHandlerName ./internal/api/...           # Run a single test
```

**Lint & Build (via Dagger):**
```bash
dagger call -m ./.dagger/claim-machinery-api lint --src . export --path=/tmp/lint-report.txt --progress plain
dagger call -m ./.dagger/claim-machinery-api build-and-test --src . --progress plain
dagger call -m ./.dagger/claim-machinery-api build --src . --bin-name=claim-machinery-api export --path=/tmp/go/build --progress plain
```

**Task runner (Taskfile.yaml):**
```bash
task do                          # Interactive task selector
task run-local-go                # Run API locally
task lint                        # Lint via Dagger
task build-test-api              # Build + test via Dagger
task pr                          # Full PR workflow: lint, build, test, scan
task commit                      # Commit with pre-commit validation
```

## Architecture

```
cmd/                     Cobra CLI commands (server, render, version)
internal/
  api/                   HTTP layer: Gorilla Mux router, handlers, middleware (CORS, logging, request ID, error recovery)
  app/                   Business logic: template loading, profile parsing, parameter merging, rendering orchestration
  render/                KCL execution engine (OCI-based via CLI, file-based via Go SDK)
  claimtemplate/         Domain model: ClaimTemplate struct, YAML deserialization; spec.xr (xr.go: CheckXR at load, CheckRenderedXR after every render in Server.order); spec.usage (user-facing) and spec.platformUsage (platform-facing, #200) (usage.go: CheckUsage on both at load, placeholders .order/.params/.xr/.live/.cluster, #198)
  notify/                Homerun2 (omni-pitcher) notification sender
  dispatch/              Optional order as PR: GitHub App token + workflow_dispatch of the GitOps order workflow
  suggest/               Optional suggestions from free text: OpenAI-compatible client, prompts, validation; suggesttest/ is a fake endpoint for tests
  auth/                  Optional order auth: ZITADEL JWT via go-oidc, portal-forwarded identity for UI orders; authtest/ is a fake issuer for tests
  version/               Build metadata (set via ldflags)
```

**Request flow:** HTTP handler -> `app.BuildParameterValues` (merge defaults + request params) -> `app.RenderTemplate` -> `render.KCL` execution -> JSON response -> (async) `notify.SendHomerunMessage`

**Template loading:** Templates come from two sources merged at startup:
1. Directory scan (`TEMPLATES_DIR` env var / `--templates-dir` flag) - loads all YAML files
2. Profile file (`TEMPLATE_PROFILE_PATH` / `--template-profile-path`) - YAML file listing template URLs and local paths; profile entries override directory entries by `metadata.name`. An entry may be `{source, profiles}` (#180, `internal/app/entry.go`): its profiles replace the template's `spec.profiles`; any failure of such an entry refuses the template by name (in `missingTemplates`, served from no source, `app.FilterRefused`); name never known (and no `name:` key) = only templates with deployment profiles served; a pinned copy never loses to an unpinned one, different pins refuse the name (`app.MergeTemplate`); `/health` lists `templatesWithDeploymentProfiles` and `withheldTemplates`

## API Endpoints

- `GET /api/v1/claim-templates` - List all templates
- `GET /api/v1/claim-templates/{name}` - Get specific template; with a bearer token `identity: owner` parameters carry the caller's `allowedOwners`/`anyOwner` (#147, `withAllowedOwners` in `internal/api/identity.go`)
- `GET /api/v1/whoami` - Bearer token identity: userRef, roles, groups, admin, mayOrder; 404 while auth is off (#147)
- `POST /api/v1/claim-templates/{name}/order` - Render template with `{"parameters": {...}}` body and send the homerun notification; `?notify=false` renders only (#144, render-only clients such as `claims render --stdout`)
- `POST /api/v1/claim-templates/{name}/order-pr` - Order as PR (#131, `internal/api/orderpr.go`): validates like order, then `workflow_dispatch`es the GitOps repo's `dispatch-order-claim.yaml` through a GitHub App (`internal/dispatch`, fake GitHub in `internal/dispatch/dispatchtest`); 404 unless both `AUTH_OIDC_ISSUER` and `GITHUB_DISPATCH_*` are set; the UI's "Order as PR" button and `/ui/order-pr/{orderID}` polling follow the same gate
- `POST /api/v1/claim-templates/suggest` - Free text to a suggested template and parameters (#146, `internal/suggest`, handler `internal/api/suggest.go`); 404 unless `SUGGEST_LLM_*` is set; same login as an order; the model only proposes, values go through `CheckParams` on the caller's effective template; nothing is rendered or ordered; intent and values are logged at debug only
- `GET /health` (liveness, always 200), `GET /ready` (503 while a remote profile that failed at startup is still being retried; the catalog is empty meanwhile, #180), `GET /version`, `GET /docs`, `GET /openapi.yaml`
- `GET /ui/` - web UI (`internal/api/ui.go`, templates and vendored htmx embedded from `internal/api/ui/`); renders through `Server.order`, the same path as the order endpoint; its Preview button passes `notify=false`, Order sends the homerun notification

Responses use Kubernetes-style format with `apiVersion: api.claim-machinery.io/v1alpha1` and `kind` fields.

## Key Environment Variables

| Variable | Purpose | Default |
|---|---|---|
| `PORT` | HTTP server port | `8080` |
| `BASE_PATH` | Prefix of UI, docs and API behind sthings-portal (e.g. `/claims`); `/health` and `/api/v1` also stay at the root | - |
| `TEMPLATES_DIR` | Local template directory | - |
| `TEMPLATE_PROFILE_PATH` | Profile YAML path | - |
| `DEBUG` | Enable debug logging (`1`/`true`/`yes`) | off |
| `ENABLE_TEST_ROUTES` | Enable `/__test/*` endpoints | off |
| `LOG_FORMAT` | Log format (`json` or text) | text |
| `ENABLE_HOMERUN` | Enable homerun2 notifications (`true`/`1`/`yes`) | off |
| `HOMERUN_URL` | Omni-pitcher base URL (e.g. `https://pitcher.example.com`) | - |
| `HOMERUN_AUTH_TOKEN` | Bearer token for pitcher `/pitch` endpoint | - |
| `RELOAD_INTERVAL` | Profile auto-reload interval (e.g. `2m`, `30s`, `0` to disable) | `2m` |
| `AUTH_OIDC_ISSUER` | OIDC issuer (ZITADEL); set = `POST .../order` and the UI's Order need a JWT (`internal/auth`) | - (off) |
| `AUTH_OIDC_AUDIENCE` | Accepted `aud` values, comma list (required with the issuer) | - |
| `AUTH_OIDC_CA_FILE` | PEM bundle trusted for the issuer | - |
| `AUTH_ORDER_ROLES` | Roles allowed to order (comma list); empty = any valid token | - |
| `AUTH_ROLES_CLAIM` | Claim holding the roles | `urn:zitadel:iam:org:project:roles` |
| `AUTH_TEMPLATES_WITHOUT_ORDER_ROLES` | Who may order a template without `orderRoles`: `any` or `admin` (fail closed), decided in `auth.Config.MayOrder` (#170) | `any` |
| `AUTH_TRUST_FORWARDED_USER` | UI order accepts sthings-portal's `X-Forwarded-User`/`X-Forwarded-Groups` (never the API) | `false` |
| `GITHUB_DISPATCH_APP_ID` / `_INSTALLATION_ID` / `_PRIVATE_KEY_FILE` | GitHub App for order as PR; all three, plus `AUTH_OIDC_ISSUER`, turn it on | - (off) |
| `SUGGEST_LLM_BASE_URL` / `_MODEL` / `_API_KEY_FILE`, `SUGGEST_TIMEOUT` | OpenAI-compatible endpoint for suggestions; base URL and model turn it on | - (off), `30s` |
| `GITHUB_DISPATCH_REPO` / `_WORKFLOW` / `_REF` / `_API_URL` | Where the order workflow runs | `stuttgart-things/stuttgart-things`, `dispatch-order-claim.yaml`, `main`, `https://api.github.com` |

## Testing Conventions

- Uses `testify` for assertions (`assert.*`, `require.*`)
- Test files live alongside source (`*_test.go`)
- Test fixtures in `internal/claimtemplate/testdata/` (YAML ClaimTemplate files)
- HTTP handler tests use `httptest.NewRequest` / `httptest.NewRecorder`

## CI/CD

- **Dagger module** in `.dagger/claim-machinery-api/` provides: `build`, `build-and-test`, `lint`, `test`, `build-image`, `scan-image`, `run-api`
- **GitHub Actions** in `.github/workflows/` for PR validation and image builds
- **GoReleaser** (`.goreleaser.yaml`) for multi-platform binary releases
- **Pre-commit hooks** configured in `.pre-commit-config.yaml` (trailing whitespace, YAML validation, secret detection, shellcheck, hadolint)

## ClaimTemplate Schema

Templates are YAML files with `apiVersion`, `kind: ClaimTemplate`, `metadata` (name, description, tags), and `spec` containing:
- `kclModuleRef` - OCI reference for the KCL module to execute
- `parameters[]` - Each has: name, type (string/boolean/integer), default, enum, pattern, hidden, multiselect, allowRandom, changeable (an order may change it later, machinery-order-service ADR 0009; `CheckChangeable` at load: not with identity, not on secret keys), showWhen, enumWhen (#135, `internal/claimtemplate/conditions.go`; `CheckParams` validates orders before KCL → 400 `{"error":"invalid parameters","fields":{...}}`, a KCL assert → 400 with its message via `render.AssertError`)

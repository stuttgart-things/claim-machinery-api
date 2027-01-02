# Claim Machinery API

```
███╗   ███╗ █████╗  ██████╗██╗  ██╗██╗███╗   ██╗███████╗██████╗ ██╗   ██╗
████╗ ████║██╔══██╗██╔════╝██║  ██║██║████╗  ██║██╔════╝██╔══██╗╚██╗ ██╔╝
██╔████╔██║███████║██║     ███████║██║██╔██╗ ██║█████╗  ██████╔╝ ╚████╔╝
██║╚██╔╝██║██╔══██║██║     ██╔══██║██║██║╚██╗██║██╔══╝  ██╔══██╗  ╚██╔╝
██║ ╚═╝ ██║██║  ██║╚██████╗██║  ██║██║██║ ╚████║███████╗██║  ██║   ██║
╚═╝     ╚═╝╚═╝  ╚═╝ ╚═════╝╚═╝  ╚═╝╚═╝╚═╝  ╚═══╝╚══════╝╚═╝  ╚═╝   ╚═╝
```

A Backstage-compatible API for discovering, managing, and rendering KCL-based Crossplane claim templates.

**[Documentation](https://stuttgart-things.github.io/claim-machinery-api/)**

## Features

| Feature | Description |
|---------|-------------|
| Template Discovery | Browse and search KCL-based Crossplane claim templates |
| Template Details | Get schema information including parameters, validation rules, and UI hints |
| Claim Rendering | Render claims with custom parameters using KCL |
| Homerun2 Notifications | Optional event notifications via homerun2 omni-pitcher on claim orders |
| Backstage Integration | Native support for Backstage Software Catalog |
| OCI Support | Load templates from OCI registries |
| Parameter Schema | Exposes parameter metadata (types, enums, patterns, defaults) for client-side validation |
| Interactive CLI | Terminal UI for rendering claims with forms, dropdowns, and live YAML preview |

> **Note:** Authentication and authorization are not built into the API. These are expected to be handled by an upstream API gateway or service mesh.

## Architecture

```
┌──────────────────────────────────────────┐
│           HTTP Request                   │
├──────────────────────────────────────────┤
│  Middleware (CORS, logging, request ID,  │
│             error/panic recovery)        │
├──────────────────────────────────────────┤
│  API Handlers (list, get, order claims)  │
├──────────────────────────────────────────┤
│  Application Layer                       │
│  - Parameter merging with defaults       │
│  - Template loading (dir + profile)      │
├──────────────────────────────────────────┤
│  KCL Rendering Engine                    │
│  - OCI-based (kcl run oci://...)         │
│  - File-based (Go SDK)                   │
├──────────────────────────────────────────┤
│  External: OCI Registries (ghcr.io)      │
└──────────────────────────────────────────┘
```

**Tech stack:** Go, Gorilla Mux, KCL SDK, Cobra, Charmbracelet (bubbletea/huh)

## Quick Start

```bash
git clone https://github.com/stuttgart-things/claim-machinery-api.git
cd claim-machinery-api
go mod download

# Run API server (default when no subcommand is given)
go run main.go

# Or explicitly
go run main.go server

# Interactive CLI
go run main.go render
```

The server loads templates from `tests/profile.yaml` by default and listens on port `8080`.

## API Endpoints

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/api/v1/claim-templates` | GET | List the claim templates, by name; with a bearer token only those the caller may order, each as its role profile narrows it (see [Order authentication](#order-authentication-optional)) |
| `/api/v1/claim-templates/{name}` | GET | Get template details with parameter schema; with a bearer token the caller's effective schema with `profile` and `mayOrder`, and `identity: owner` parameters list the caller's `allowedOwners` |
| `/api/v1/whoami` | GET | The bearer token's identity: user ref, roles, the groups they map to, admin, mayOrder, and the templates it may order with their profile (404 while order auth is off) |
| `/api/v1/claim-templates/{name}/order` | POST | Render a claim with custom parameters |
| `/api/v1/claim-templates/{name}/order-pr` | POST | Order through a GitOps pull request (off by default, see [Order as PR](#order-as-pr-optional-off-by-default)) |
| `/api/v1/claim-templates/suggest` | POST | Free text to a suggested template and parameters (off by default, see [Suggest](#suggest-optional-off-by-default)) |
| `/health` | GET | Health check |
| `/version` | GET | Build version metadata |
| `/openapi.yaml` | GET | OpenAPI specification |
| `/docs` | GET | OpenAPI documentation (Redoc UI) |
| `/ui/` | GET | Web UI: browse templates, fill in the generated form, render (a browser opening `/` lands here) |

### List Templates

```bash
curl http://localhost:8080/api/v1/claim-templates
```

Response:

```json
{
  "apiVersion": "api.claim-machinery.io/v1alpha1",
  "kind": "ClaimTemplateList",
  "items": [
    {
      "apiVersion": "resources.stuttgart-things.com/v1alpha1",
      "kind": "ClaimTemplate",
      "metadata": {
        "name": "volumeclaim",
        "title": "Crossplane Volume Claim",
        "description": "Creates a persistent volume claim via Crossplane",
        "tags": ["storage", "crossplane"]
      },
      "spec": { "type": "volumeclaim", "source": "oci://...", "parameters": [...] }
    }
  ]
}
```

### Get Template Details

```bash
curl http://localhost:8080/api/v1/claim-templates/volumeclaim
```

Returns the full `ClaimTemplate` object including all parameter definitions (type, enum, default, required, pattern, etc.).

#### The XR a template renders (`spec.xr`, optional)

A template may declare the XR every render of it is, so clients know the kind
before they render (e.g. an order service that offers a template only on the
management clusters that take that kind, or names the order file after it):

```yaml
spec:
  type: xr-minio-bucket
  xr:
    apiVersion: storage.example.com/v1alpha1   # group/version
    kind: MinioBucket
```

- Served as it is in the list, the detail and every caller's effective view.
- Both fields or none: an incomplete `spec.xr` (or an `apiVersion` that is
  not `group/version`) makes the template invalid; it is not loaded and shows
  in `/health` (`invalidTemplates`).
- Every render is checked against it: the render's XR is the first document
  with the `stuttgart-things.com/source-path` annotation, else the first
  object. Another apiVersion or kind is the template's fault: the order (API
  and UI, also order-pr) answers 500 and nothing is handed out or notified;
  the local `render` command exits with an error. A render with no object
  at all (e.g. only a top-level `items:` list) is refused the same way. A KCL module's golden test
  should check the same, so a mismatch is caught before a release.

#### How to use what was ordered (`spec.usage`, `spec.platformUsage`, optional)

A template may say how to use what it renders: Markdown with Go
`text/template` placeholders, general for the template / XR kind, in two
texts:

- `spec.usage` is **user-facing**: what a consumer of the resource needs
  (where it is, how to reach it, a working example).
- `spec.platformUsage` (#200) is **platform-facing**: what platform
  engineers need (XR, Composition, ProviderConfig, deletion policy,
  debugging).

The API serves both unchanged (list, detail, every caller's effective view);
it does not filter them by role. machinery-order-service fills them in once
an order is Ready, merges them with the management cluster's part and decides
who sees which.

```yaml
spec:
  usage: |
    ## Using {{ .params.name }}

    {{ with .live.IP }}Connect: `ssh {{ . }}`{{ end }}
  platformUsage: |
    ## Debugging {{ .xr.name }}

    `kubectl -n {{ .xr.namespace }} get {{ .xr.kind }} {{ .xr.name }} -o yaml`
    on {{ .cluster.name }}, then its Composition and ProviderConfig.
```

| Placeholder | What |
|---|---|
| `.order` | `id`, `name`, `requestedBy`, `owner`, `template`, `managementCluster`, `phase`, `pr` |
| `.params` | the order's parameters (map, e.g. `.params.name`) |
| `.xr` | `apiVersion`, `kind`, `name`, `namespace` |
| `.live` | machinery info fields of the XR (map, e.g. `.live.IP`) |
| `.cluster` | `name` of the management cluster |

- Both texts have the same placeholders and check; an error names the field.
- Checked at load: the text must parse as a Go template, without functions
  beyond text/template's built-ins (`if`, `with`, `range`, `index`,
  `printf`, ...), and use no other top-level field (`.foo` or `$.foo`).
  Otherwise the template is invalid: not loaded, listed in `/health`
  (`invalidTemplates`). Inside `range` and `with` the dot is the element, so
  only `$.x` is checked there; `{{define}}` bodies are not checked.
- No secrets in the text, only references (where a secret lives, which
  command reads it).

### Render a Claim

```bash
curl -X POST http://localhost:8080/api/v1/claim-templates/volumeclaim/order \
  -H "Content-Type: application/json" \
  -d '{"parameters": {"namespace": "production", "storage": "100Gi"}}'
```

Response:

```json
{
  "apiVersion": "api.claim-machinery.io/v1alpha1",
  "kind": "OrderResponse",
  "metadata": {
    "name": "volumeclaim",
    "timestamp": "2025-01-10T12:00:00Z"
  },
  "rendered": "apiVersion: sthings.io/v1alpha1\nkind: VolumeClaim\n...",
  "parameters": {"name": "example", "storage": "10Gi", "storageClassName": "standard"}
}
```

`parameters` are the values the template was rendered with: yours plus what
your role profile and the template filled in (defaults, fixed and hidden
values). Clients that describe the order later read them instead of the
template's defaults.

Extract just the YAML:

```bash
curl -s -X POST http://localhost:8080/api/v1/claim-templates/volumeclaim/order \
  -H "Content-Type: application/json" \
  -d '{"parameters": {"namespace": "production", "storage": "100Gi"}}' | jq -r '.rendered'
```

Passing an empty body `{}` renders with all default values.

Invalid parameters are refused before KCL runs (#135) with **400** and the
fields: `{"error":"invalid parameters","fields":{"size":"use_case dev allows large or xlarge, got small"}}`
(`required`, `enum`, `enumWhen`, `pattern`, `minLength`/`maxLength`;
values of parameters hidden by `showWhen` are ignored). A failing `assert`
of the KCL module is a 400 with only its message
(`{"error":"use_case dev needs size large or xlarge, got small"}`); other
render failures stay 500. See
[Parameter Conditions](docs/claim-template-schema.md#parameter-conditions).
With order auth, the check is against the caller's role profile, and a
non-admin may send only the template's parameters (see
[Checking an order against the profile](#checking-an-order-against-the-profile)).

Every order sends the homerun notification. A caller that only wants to see
the rendered claim (e.g. `claims render --stdout` / `--dry-run`) adds
`?notify=false` (#144): same checks, auth and response, no notification.

```bash
curl -s -X POST 'http://localhost:8080/api/v1/claim-templates/volumeclaim/order?notify=false' \
  -H "Content-Type: application/json" \
  -d '{"parameters": {"namespace": "production"}}' | jq -r '.rendered'
```

The order request supports an optional `author` field for tracking who ordered the resource:

```bash
curl -X POST http://localhost:8080/api/v1/claim-templates/volumeclaim/order \
  -H "Content-Type: application/json" \
  -d '{"author": "jane.doe", "parameters": {"namespace": "production"}}'
```

<details>
<summary><strong>More Examples (HarborProject)</strong></summary>

```bash
# With default parameters
curl -X POST http://localhost:8080/api/v1/claim-templates/harborproject/order \
  -H "Content-Type: application/json" \
  -d '{}'

# With custom parameters
curl -X POST http://localhost:8080/api/v1/claim-templates/harborproject/order \
  -H "Content-Type: application/json" \
  -d '{
    "parameters": {
      "projectName": "my-app-project",
      "harborURL": "https://harbor.idp.kubermatic.sva.dev",
      "storageQuota": 10737418240,
      "harborInsecure": false,
      "providerConfigRef": "default"
    }
  }'
```

</details>

### Health & Version

```bash
curl http://localhost:8080/health
# {"status":"healthy","timestamp":"2025-01-10T12:00:00Z"}

curl http://localhost:8080/version
# {"version":"dev","commit":"none","buildDate":"unknown"}
```

### Web UI

`/ui/` lists the templates (search and tag filter) and generates an order
form from each template's `spec.parameters`: `enum` → select (plus
"random" with `allowRandom`), `multiselect` → checkboxes, `boolean` →
true/false, everything else a text field with `pattern`/`minLength`/`maxLength`
checks. Fields whose `showWhen` does not match are hidden and not sent,
selects offer only the values `enumWhen` allows (#135).
`hidden` parameters keep their defaults, an empty field falls back to
the default or the profile function (`valueFrom`). **Preview** only renders;
**Order** goes through the same code path as `POST …/order`, including the
homerun notification. Both show the YAML with copy and download; Enter in a
field previews. An order confirms what was ordered, by whom and for which
owner, and replaces the buttons with "new order", so one click is one order;
the UI does not keep or track orders. With [order auth](#order-authentication-optional)
the form names the login ("Ordering as user:default/…"), `identity: user`
parameters are set from it, and an `identity: owner` field offers the login
and its groups (admins may type any owner). A preview with a login binds
these values like the order would; one the order would refuse says why (#138). Values are passed as strings, like
the interactive CLI. Secrets are not part of the form — they are encrypted
client-side and never pass through the API. **Order as PR** (only when
[enabled](#order-as-pr-optional-off-by-default)) has the GitOps repository open
the pull request instead and shows the run, then the pull request link.

Behind [sthings-portal](https://github.com/stuttgart-things/sthings-portal/issues/23)
set `BASE_PATH` (e.g. `/claims`, KCL `config.basePath`): UI, docs and API
then answer under the prefix, which the portal forwards unchanged.
`/health` and `/api/v1/…` stay at the root as well, so in-cluster clients
such as Backstage keep their URL.
Inside the portal's frame the UI drops its brand and footer and shows one
compact line (the portal names the service); a request through the portal
(`X-Forwarded-Prefix`) links the portal's design tokens
(`/static/homerun2-tokens.css`), which the UI's colours are built on.

### Order authentication (optional)

`POST /api/v1/claim-templates/{name}/order` is the only endpoint with side
effects (homerun notification, profile functions calling other services). It
can require a JWT of an OIDC issuer — the lab ZITADEL. **Off by default**:
without `AUTH_OIDC_ISSUER` ordering stays open, exactly as before. Read
endpoints, the UI's preview, `/health`, `/version` and `/openapi*` need no
token; the template list and detail need one only with
`AUTH_LIST_REQUIRES_TOKEN`, and refuse a token that fails verification (see
the effective schema below).

| Variable | Purpose | Default |
|---|---|---|
| `AUTH_OIDC_ISSUER` | Issuer URL, e.g. `https://zitadel.sthings-infra.4sthings.tiab.ssc.sva.de`. Set = ordering needs `Authorization: Bearer <JWT>` | - (off) |
| `AUTH_OIDC_AUDIENCE` | Accepted `aud` values, comma list (ZITADEL project ID and/or client IDs); required with the issuer | - |
| `AUTH_OIDC_CA_FILE` | PEM bundle trusted for the issuer in addition to the system roots (the labs' ZITADEL use Vault PKI certificates; mount e.g. trust-manager's bundle) | - |
| `AUTH_ORDER_ROLES` | Roles of which the orderer needs one (comma list, e.g. `portal-admin`); empty = any valid token | - |
| `AUTH_ROLES_CLAIM` | Claim holding the roles (list, comma string, or object whose keys are the roles) | `urn:zitadel:iam:org:project:roles` (project-specific `urn:zitadel:iam:org:project:<id>:roles` is read too) |
| `AUTH_TRUST_FORWARDED_USER` | `true`: the web UI's **Order** accepts the identity sthings-portal forwards (`X-Forwarded-User`, roles from `X-Forwarded-Groups`) | `false` |
| `AUTH_ADMIN_ROLES` | Roles that may name any owner and order every template, whatever its `orderRoles` (comma list) | - |
| `AUTH_TEMPLATES_WITHOUT_ORDER_ROLES` | Who may order a template without `orderRoles` (#170): `any` = every caller with a valid token (and one of `AUTH_ORDER_ROLES`), `admin` = only `AUTH_ADMIN_ROLES`. Another value stops the server at startup | `any` |
| `AUTH_REQUIRE_ROLE_COVERAGE` | `true`: a non-admin caller to whom no role profile of a template applies (no profile names one of its roles, no `"*"` profile) may not order that template instead of getting the full form (see *Role coverage* below). Off, such a caller gets the full template as before | `false` |
| `AUTH_LIST_REQUIRES_TOKEN` | `true`: without a bearer token the template list is empty and the template detail answers 401 (#154). Off, callers without a token (e.g. Backstage fields behind a proxy without auth) read the full templates as before. A token that fails verification is refused (401) either way | `false` |
| `AUTH_SERVICE_CALLERS` | Token subjects (`sub`, the machine user's ID; comma list) of order services such as machinery-order-service. Only they may send the parameters an order service sets on every order (`order_id`, `management_cluster`, `requested_by`, `source_path`, `environment_config`) to a template that does not declare them (#154) | - |
| `AUTH_ROLE_GROUPS` | Role -> Backstage group for `identity: owner` (`role=group:default/x`, comma list); replaces the explicit defaults, the `backstage-team-` prefix stays | sthings-backstage's: `backstage-platform=group:default/platform-team,backstage-developer=group:default/guests` |

With the issuer set, the order endpoint checks the token with
[`github.com/coreos/go-oidc/v3`](https://github.com/coreos/go-oidc): signature
against the issuer's JWKS (OIDC discovery, keys cached and refreshed on
rotation), `iss`, `exp`, `nbf`, and that `aud` contains one of
`AUTH_OIDC_AUDIENCE`. Answers: **401** (with `WWW-Authenticate: Bearer`)
without or with an invalid token, **403** when `AUTH_ORDER_ROLES` is set and
the token has none of them, **503** when the issuer cannot be reached. The
issuer is contacted lazily, so an unreachable ZITADEL does not stop the
service from starting. The token's `preferred_username` (else `email`, else
`sub`) becomes the order's `author` when the request names none, and every
authorized order is logged with user and subject. ZITADEL's JWT access tokens
carry neither name (only `sub`; the name claims are in its ID tokens), so for
a token without both the service asks the issuer's `userinfo_endpoint` with
the same token and caches the answer until the token expires: a userinfo
about another `sub` or a 401/403 there is an invalid token (401), an
unreachable or failing userinfo is a 503.

```bash
curl -X POST https://claims.example/api/v1/claim-templates/volumeclaim/order \
  -H "Authorization: Bearer $CLAIM_API_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"parameters": {"namespace": "production"}}'
```

**Getting a token (ZITADEL).** Callers without a user (CLI in pipelines,
Backstage backend, workflows) use a *machine user* in the project's org:

1. Create a machine user and set its **Access Token Type to JWT** (the
   default, *Bearer*, issues opaque tokens this service cannot verify).
2. Grant it a project role (e.g. the one in `AUTH_ORDER_ROLES`).
3. Get a token with client credentials (client secret of the machine user)
   or the JWT profile grant (key file), asking for the project audience and
   roles:

```bash
curl -s -u "$CLIENT_ID:$CLIENT_SECRET" "$ISSUER/oauth/v2/token" \
  -d grant_type=client_credentials \
  -d scope="openid profile urn:zitadel:iam:org:project:id:$PROJECT_ID:aud urn:zitadel:iam:org:projects:roles" \
  | jq -r .access_token
```

The `…:aud` scope puts the project ID into `aud` (use it as
`AUTH_OIDC_AUDIENCE`); roles only show up in the token when the project
asserts them (*Assert Roles on Authentication*) or the roles scope is asked
for. A personal access token of a machine user works as well, as long as the
user's token type is JWT.

**Who orders: identity-bound parameters (#122).** With auth on, a template
can bind parameters to the login instead of trusting what the caller sends,
and limit who may order it:

```yaml
spec:
  orderRoles: [backstage-developer, backstage-platform]   # optional
  parameters:
    - name: requested_by
      type: string
      hidden: true
      identity: user      # set from the login; another value -> 400
    - name: owner
      type: string
      identity: owner     # empty -> the login; else the login or one of its groups (admin: any) -> else 403
```

The values are what sthings-backstage's ZITADEL sign-in makes of the same
token, so Backstage shows the order under the right user and group:

- the user is `user:default/<preferred_username without the login domain>`
  (`patrick@sthings.example` -> `user:default/patrick`); a login that is no
  valid Backstage entity name cannot order identity-bound templates (403)
- the groups come from the roles: `backstage-platform` ->
  `group:default/platform-team`, `backstage-developer` ->
  `group:default/guests` (replace these with `AUTH_ROLE_GROUPS`,
  `role=group:default/x,...`), and by name `backstage-team-<t>` ->
  `group:default/<t>` -- not when `<t>` starts with `order-` or names an
  explicit role group (`backstage-team-platform-team` gives nothing). Unlock
  roles (`order-<what>`) give no group here: they unlock templates in
  Backstage and never own an order
- `AUTH_ADMIN_ROLES` (comma list, e.g. `backstage-platform`) may name any
  owner and order every template whatever its `orderRoles`

**Templates without `orderRoles` (#170).** By default
(`AUTH_TEMPLATES_WITHOUT_ORDER_ROLES=any`) a template without `orderRoles` is
open to every authenticated caller, including one whose only role is a
narrow unlock role, and with the full form. With `admin` it fails closed: only
admins may order it. A non-admin then gets the same answer everywhere: the
list leaves it out, the detail says `mayOrder: false`, an order (API or UI,
bearer or forwarded identity) answers 403 `forbidden: missing role for this
template`, and `whoami` does not list it. The startup and reload logs list
these templates (`[auth] templates without orderRoles (...)`), and
`GET /health` shows them as
`templatesWithoutOrderRoles: {"mode": "any", "templates": [...]}` while order
auth is on (with `"templates": []` once every template declares `orderRoles`),
so the effect of switching can be checked before and after.
Recommended: declare `orderRoles` on every template, then switch to `admin`.

**Role profiles: reduced forms per role (#154).** A template can narrow its
form for some roles. Profiles are checked top to bottom, the first naming one
of the caller's roles applies (`"*"` = any role, as the last entry); admins
(`AUTH_ADMIN_ROLES`) get the full template, and a role no profile names gets
it too (if it may order: `orderRoles`), unless `AUTH_REQUIRE_ROLE_COVERAGE`
refuses it (see *Role coverage* below). Usernames never go into templates:
unlock a user by giving them a role in ZITADEL.

```yaml
spec:
  orderRoles: [backstage-developer, backstage-platform]
  profiles:
    - roles: [backstage-developer]
      parameters:
        size:      {enum: [small, medium]}   # subset of the template's enum
        lab:       {fixed: labul-proxmox}    # set, shown read-only; another value refused
        use_case:  {enum: [baseos, dev]}
        dev_go_version: {hidden: true}       # not shown; keeps the template's default
        name:      {pattern: "^dev-", maxLength: 20}  # in addition to the template's own
    - roles: [backstage-team-hill-valley]
      parameters:
        size: {enum: [medium, large], default: medium}  # the template's default small is not in this enum
```

A profile may **only narrow**: `enum` values and `fixed` must be allowed by
the template (enum, pattern, length, type), `hidden` needs a template default,
`pattern` applies in addition to the template's, `minLength`/`maxLength` only
stricter. Fields bound to the login (`identity`) cannot be `fixed` or
`hidden`. `default` sets the value the profile's form starts with; it must
pass the template and the profile's limits. The form's default is never moved
silently: when the template's default does not pass the profile's limits
(e.g. it is not in the profile's `enum`), the profile must set its own
`default`. A profile that widens the template, starts its form with a value it
does not allow, names an unknown parameter or can never apply (after a `"*"`
profile) makes the template **invalid**: it is not loaded, the loader logs
why, and `GET /health` lists it under `invalidTemplates` (still 200: the other
templates serve).

**Role coverage (`AUTH_REQUIRE_ROLE_COVERAGE`).** A role in `orderRoles`
that no profile names (and no `"*"` profile covers) gets the full template:
it fails open. With `AUTH_REQUIRE_ROLE_COVERAGE=true` it fails closed: a
non-admin caller to whom no profile of the template applies may not order
it. The profiles are the ones the template is served with (the profile
file's entry when it has some, else `spec.profiles`). Such a caller gets the
same answer everywhere: the list leaves the template out, the detail says
`mayOrder: false`, an order (API, order as PR, UI with bearer or forwarded
identity) answers 403 `forbidden: no role profile for this template`, and
`whoami` does not list it. A caller with another role a profile names gets
that profile, as before. Admins (`AUTH_ADMIN_ROLES`) are always covered.
Order services (`AUTH_SERVICE_CALLERS`) are covered by the roles of their own
token, like any caller: ordering for an owner does not change the profile.
A template without `orderRoles` open to any caller counts as the role `"*"`,
covered only by a `"*"` profile.

While order auth is on, the startup and reload logs list the uncovered roles
(`[auth] orderRoles without a role profile (...)`) and `GET /health` shows
them, whatever the switch:

```json
"uncoveredOrderRoles": {"mode": "fail-open", "templates": {"app": ["team-b"], "open": ["*"]}}
```

`mode` is `fail-open` (switch off: these roles get the full template) or
`fail-closed` (switch on: they are refused); `"templates": {}` once every
role is covered. `/health` stays `200`/`healthy` either way, so a probe
alerts on a non-empty `templates`.

Mind what the switch does to templates without profiles: with it on, a
template whose `orderRoles` contain non-admin roles but which has **no
profiles at all** becomes admin-only. With
`AUTH_TEMPLATES_WITHOUT_ORDER_ROLES=any`, every template without
`orderRoles` becomes admin-only too, unless it has a `"*"` profile.
Recommended: cover every role (or add a `"*"` profile), check that
`GET /health` shows `uncoveredOrderRoles.templates` as `{}`, then switch on.

Profiles that pin deployment-specific values can live in the deployment's
profile file instead of the template: an entry `{source, profiles}` replaces
the template's `spec.profiles` (#180, see *Template Profile* below and
[docs/template-spec.md](docs/template-spec.md#role-profiles-from-the-profile-file-180)).

**The effective schema per caller.** With order auth on, the read endpoints
answer per caller (and say so with `Vary: Authorization`):

| Caller | `GET /claim-templates` | `GET /claim-templates/{name}` |
|---|---|---|
| no token, `AUTH_LIST_REQUIRES_TOKEN` off (default) | all templates as they are, as before | the template as it is |
| no token, `AUTH_LIST_REQUIRES_TOKEN` on | empty list | 401 |
| a token that fails verification | 401 | 401 |
| a valid token | the templates it may order, each its effective schema | its effective schema, also for a template it may not order (`mayOrder: false`) |

A caller who sends a token never silently gets the full view: a bad token is
refused, whatever the switch. The effective schema is the template with the
caller's profile applied: `enum` narrowed (clients intersect it with
`enumWhen` as before), a `fixed` field as `fixed: true` + the value as
`default` (a fixed string also gets `enum: [value]`), shown read-only, a
`hidden` field as `hidden: true` + `fixed: true` with the template's default,
not shown (#179: clients tell the two apart by `hidden`),
a profile `pattern` as `pattern` when the template has none, else as
`profilePattern` (both apply), the stricter lengths, the profile's `default`.
`spec.profiles` is left out. Next to the template it carries

```json
"profile": {"match": "profile", "index": 0, "roles": ["backstage-developer"]},
"mayOrder": true
```

`match` is `admin` (the full template), `profile` (`spec.profiles[index]`) or
`none` (no profile names the caller's roles: the full template; with
`AUTH_REQUIRE_ROLE_COVERAGE` also `mayOrder: false`). (The top-level
`profile` is the role profile; `metadata.profile` stays the template source the
template was loaded from.) An `enum` on an `identity: owner` parameter also
narrows its `allowedOwners`. `GET
/api/v1/whoami` lists the templates the caller may order with the same
`profile` under `templates`. Without `AUTH_OIDC_ISSUER` nothing changes.

#### Checking an order against the profile

With `AUTH_OIDC_ISSUER` set, every order path checks the parameters against
the caller's effective template: `POST .../order`, `POST .../order-pr` and the
web UI's order and preview (the UI form is the effective one, too). A preview
without a login uses the full template; ordering needs the login.

- A value the template allows but the profile does not is a **400** per field
  that says so: `"size": "not allowed for your role (allowed: small, medium)"`,
  `"name": "not allowed for your role (at most 20 characters)"`. A value the template
  itself refuses keeps the template's message. All fields come in one answer,
  with the profile that applied:

  ```json
  {"error": "invalid parameters",
   "fields": {"size": "not allowed for your role (allowed: small, medium)"},
   "profile": {"match": "profile", "index": 0, "roles": ["backstage-developer"]}}
  ```
- **Hidden fields, which rule wins:** a field the *profile* fixes or hides
  (`fixed: true` in the effective view): a non-admin's value is ignored and
  replaced by the fixed value or the default, not checked. A field only the
  *template* hides (`hidden: true`, no profile limit) is hidden from forms
  only: a value sent for it is kept and checked like any other, so a value
  outside its enum, or outside an enum the profile sets on it, is a 400 for
  that field, not replaced (an order service sets such fields itself, e.g.
  `management_cluster`). A missing value
  takes the profile's default (order-pr hands it to the workflow with the
  other checked parameters); an empty value for a parameter the profile
  limits takes the default or is left out.
- **Types first:** a non-admin's every value is converted to its declared
  type before anything else, and the checks run on the converted value --
  exactly what the KCL module gets, so no other type sidesteps a pattern or
  length. `string`: a number or bool becomes its text (`runner_count: 2` →
  `"2"`); `boolean`: true/false or the strings; `integer` / `number`: a
  number or its text (no `NaN`/`Inf`); `array` and any `multiselect`: a
  list, a YAML/JSON flow list in a string (`"[ReadWriteOnce]"`), or a single
  scalar as a one-item list; a parameter without a type is a string.
  Numbers go out normalized (`"007"` → `"7"`, no hex or exponents). An
  empty value is kept only as the empty value of its type (`""`, `[]`),
  whitespace counts as empty, anything else empty is left out so the
  default applies. What does not convert is a 400 per field and the only
  message for it. A fixed controlling value is applied before anything
  else, so the fields it shows are converted and checked like the rest.
- **Parameters the template does not declare** are refused for a non-admin
  (`"cpu": "not a parameter of this template"`). Every parameter reaches the
  KCL module as a `-D` option, and modules read their inputs with
  `option(name)`, so an undeclared one would bypass the profile. Only a
  configured order service may add the parameters it sets on every order --
  `order_id`, `management_cluster`, `requested_by`, `source_path`,
  `environment_config` -- to a template that does not declare them:
  `AUTH_SERVICE_CALLERS` lists the token subjects (`sub`, the machine user's
  ID) of those services. Everybody else gets the 400; where the template
  declares such a parameter, the profile decides as for any other. An order
  service that renders with the orderer's token (machinery-order-service for
  API orders) is the orderer then: the templates it orders through declare
  the parameters it adds.
- A template the caller may not order stays a **403**, before any field
  check.
- Admins (`AUTH_ADMIN_ROLES`) get the full template and may send any
  parameter, as before. Without `AUTH_OIDC_ISSUER` nothing changes.
- A profile `fixed` on a parameter a `valueFrom` function fills makes the
  template invalid: the function would override the fixed value.

A service that renders with its own token (an order service for orders it
did not get a user token for) gets the profile of its own roles; with a
`roles: ["*"]` catch-all it needs an admin role. A profile limits the
parameters an order service sets (`management_cluster`, …) only with `enum`
or `fixed`/`hidden`: an order service reads exactly these from the effective
view to offer a template only on the clusters the role may order on, and does
not evaluate `pattern`, lengths or `enumWhen` on them; such a limit would
make it offer clusters this API then refuses with 400.

Clients can see what `owner` accepts (#147): with a bearer token,
`GET /api/v1/claim-templates/{name}` sets `allowedOwners` (the login's ref,
then its groups) and `anyOwner` (an admin) on `identity: owner` parameters,
`GET /api/v1/whoami` returns the groups, and the 403 for another owner names
the allowed values. A bare group name (`ai-personas`) is accepted when
exactly one of the login's groups has it and becomes the full ref
(`group:default/ai-personas`).

A caller value equal to the login is accepted, so a client that already
sends it keeps working. Both the API and the UI's **Order** apply the rules
(the UI never takes a hidden parameter from the form); the **Preview** is not
an order and renders without them. Without `AUTH_OIDC_ISSUER` nothing
changes.

**Web UI.** sthings-portal logs users in with ZITADEL but forwards only
`X-Forwarded-User` / `X-Forwarded-Groups` (after removing whatever the client
sent under these names), no token. So with auth on, the UI's **Order**
(`/ui/templates/{name}/render`, `_action=order`) accepts:

- a bearer token, checked like the API's, or
- with `AUTH_TRUST_FORWARDED_USER=true`, the forwarded user; with
  `AUTH_ORDER_ROLES` one of the roles must be in `X-Forwarded-Groups` (the
  portal fills it from ZITADEL's roles claim unless it is configured with
  another groups claim);
- anything else gets *Order not allowed* (401/403; htmx gets the fragment
  with 200 so it is shown) and nothing is rendered or sent. **Preview**
  stays open.

`POST …/order` never looks at the forwarded headers. They are only
trustworthy when every path to the UI goes through the portal: the service's
own host (flux `route-api` component) exposes only `/api`, `/health`,
`/version` and `/openapi*`, so `/ui` is not reachable there; any other route
or ingress to the Service must not expose `/ui` or must remove
`X-Forwarded-User` / `X-Forwarded-Groups` (Gateway API
`RequestHeaderModifier`). Pods inside the cluster can still send the headers
to the Service directly; restrict ingress to the portal and the gateway with a
NetworkPolicy where that matters.

**Rollout.** Enable per cluster only after every caller sends a token (claims
CLI, Backstage actions, k2n, …), otherwise their orders get 401. Order: create
the machine users and roles, release the callers with token support, then set
`AUTH_OIDC_ISSUER`, `AUTH_OIDC_AUDIENCE`, `AUTH_OIDC_CA_FILE` and
`AUTH_TRUST_FORWARDED_USER=true` on the cluster. Removing `AUTH_OIDC_ISSUER`
switches back.

### Suggest (optional, off by default)

`POST /api/v1/claim-templates/suggest` turns a description into a
**suggestion** for an order (#146). It renders, orders and stores nothing.

```bash
curl -X POST https://claims.example/api/v1/claim-templates/suggest \
  -H "Authorization: Bearer $CLAIM_API_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"intent": "small Ubuntu VM for two weeks"}'   # optional: "template": "<name>"
```

```json
{
  "apiVersion": "api.claim-machinery.io/v1alpha1",
  "kind": "OrderSuggestion",
  "template": "native-vm-labul-proxmox",
  "parameters": {"os": "ubuntu26", "size": "small"},
  "provenance": {
    "os": {"source": "said", "why": "Ubuntu"},
    "size": {"source": "said", "why": "small"}
  },
  "missing": ["name"],
  "questions": ["What should the VM be called?"],
  "alternatives": [],
  "notCovered": ["two weeks"],
  "model": "chat-quality"
}
```

- `template` is `""` when nothing fits. `alternatives` are other templates that
  would fit as well, or that have a value for something in `notCovered`.
- `provenance`: `said` = the intent says so, `why` is the quote (checked against
  the intent). `assumed` = the model's conclusion, `why` is its reason.
- `missing` are the parameters to ask the orderer for: required ones without a
  suggestion (free text even if it has a default, such as name `demo`), and ones
  whose suggested value or default is not allowed. They are not in `parameters`.
- `notCovered` quotes what the intent asks for but the template has no parameter
  for. The platform may do it anyway (a daily backup, for example).
- `model` is what the endpoint reports; LiteLLM reports the alias.
- `why` and `questions` are text from a model: show them as text, never as HTML.

| Variable | Purpose | Default |
|---|---|---|
| `SUGGEST_LLM_BASE_URL` | OpenAI-compatible endpoint, e.g. `https://llm.example.com/v1` | - (off) |
| `SUGGEST_LLM_MODEL` | Model or alias, e.g. `chat-quality` | - |
| `SUGGEST_LLM_API_KEY_FILE` | File with the key, mounted from a Secret; read on every call. Missing: the service starts, suggestions answer 502 until it is there | - (no key) |
| `SUGGEST_TIMEOUT` | Limit for one suggestion (one or two model calls) | `30s` |

The endpoint answers 404 unless base URL and model are set; one without the
other stops the service. A private CA has to be in the system trust store
(`SSL_CERT_DIR`). Several providers, fallbacks and budgets belong in a gateway
behind it, such as LiteLLM.

**Who may use it:** the same login as an order. Only templates the caller may
order are offered, as their role profile narrows them. Without
`AUTH_OIDC_ISSUER` it is open to everyone who reaches the API, like ordering.

**What leaves the service:** the intent, name, title, description and tags of
those templates, and the visible parameters of the chosen one. Never the caller,
hidden or fixed parameters, those bound to the login, or those the order service
sets. The intent goes out as written.

**What comes back** is checked with the rules of an order. The model cannot
choose another template or set a parameter it was not shown. Intent and values
are logged with `DEBUG` only.

| Status | Meaning |
|---|---|
| 400 / 413 | no intent, more than 2000 characters, or no valid JSON / body too large |
| 401 / 403 | no valid login / no template, or not this one, for the caller |
| 502 | the endpoint is unreachable or its answer unusable |
| 503 | the endpoint's rate limit or budget is used up |
| 504 | no answer within `SUGGEST_TIMEOUT` |

### Order as PR (optional, off by default)

**Order** ends with the rendered YAML and a homerun notification; nothing
reaches the cluster until someone commits it. **Order as PR** (#131) has the
GitOps repository open the pull request itself, the same one
`claims render --layout source-path --create-pr` or a Backstage template
opens. The API gets no write access to the repository: it only starts the
workflow `dispatch-order-claim.yaml` in `stuttgart-things/stuttgart-things`
(`workflow_dispatch`, like `claims change` does with
`dispatch-change-claim.yaml`), and that workflow runs the claims CLI.

**Off by default.** `POST /api/v1/claim-templates/{name}/order-pr`, the UI's
**Order as PR** button and `/ui/order-pr/…` exist only when **both** order
auth (`AUTH_OIDC_ISSUER`, see above) **and** the GitHub App below are
configured; otherwise the endpoint answers 404 and the UI shows no button.
Dispatch credentials without `AUTH_OIDC_ISSUER` are ignored (logged at
start), a partial set of them stops the service.

| Variable | Purpose | Default |
|---|---|---|
| `GITHUB_DISPATCH_APP_ID` | GitHub App ID (the JWT's `iss`) | - (off) |
| `GITHUB_DISPATCH_INSTALLATION_ID` | The App's installation ID on the org | - |
| `GITHUB_DISPATCH_PRIVATE_KEY_FILE` | The App's private key (PEM, PKCS#1 as GitHub hands it out, or PKCS#8); mount it from a Secret | - |
| `GITHUB_DISPATCH_REPO` | Repository the workflow lives in (`owner/name`) | `stuttgart-things/stuttgart-things` |
| `GITHUB_DISPATCH_WORKFLOW` | Workflow file | `dispatch-order-claim.yaml` |
| `GITHUB_DISPATCH_REF` | Branch the workflow runs on | `main` |
| `GITHUB_DISPATCH_API_URL` | GitHub REST API (GHES: `https://<host>/api/v3`) | `https://api.github.com` |

The App needs **`actions: write`** on the GitOps repository only (dispatch,
read runs). **`pull_requests: read`** is optional: with it the UI shows the
link of the pull request; without it (private repository) the UI links the
run, whose log names the pull request. The service signs an RS256 JWT with
the App key, exchanges it for an installation token limited to the one
repository and caches that until shortly before it expires.

What an order as PR does:

1. Checks the bearer token (API) or the portal's forwarded user (UI)
   exactly like **Order**, including `AUTH_ORDER_ROLES`, the template's
   `orderRoles` and the identity-bound parameters (#122).
2. Renders once without notification, so parameters the template rejects
   fail here (422), not in the workflow.
3. Starts the workflow with the inputs `template`, `params` (the caller's
   parameters as JSON; defaults and profile functions resolve again when the
   workflow renders), `requested_by` (**always the verified login**, never a
   form or body field), `reason` (optional, up to 500 characters) and
   `order_id` (`cma-<12 hex>`, the run's name and a line in the PR body).
4. Answers **202** with the run URL (`run.url`), or the workflow URL when
   the run did not show up within a few seconds, and sends a homerun
   notification (title `Claim Order (PR): <template>`) linking the run when
   notifications are on. The UI polls the run and shows the pull request
   link once the run has opened it.

```bash
curl -X POST https://claims.example/api/v1/claim-templates/volumeclaim/order-pr \
  -H "Authorization: Bearer $CLAIM_API_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"parameters": {"namespace": "production"}, "reason": "team storage"}'
```

**Not possible (422):** templates that create secrets (the UI does not
handle secrets, and the claims CLI's `source-path` layout refuses them), and
templates with an `identity: user` parameter: the workflow renders through
this API with its own machine login, which would no longer match the
orderer. Order those with the claims CLI.

**The workflow needs the API too.** `claims render` in the workflow calls
`POST …/order` of the `CLAIM_API_URL` it is given. With auth on, the
workflow's machine user needs a JWT (`CLAIM_API_OIDC_*`) and, for templates
with `identity: owner`, a role in `AUTH_ADMIN_ROLES` (it names the orderer
as owner). That render also sends the usual order notification.

## Usage

### API Server (Default)

```bash
# Default when no subcommand is given
claim-machinery-api

# Or explicitly
claim-machinery-api server
```

### Interactive CLI

```bash
claim-machinery-api render
```

Features: template selection, dynamic parameter forms, enum dropdowns, random value selection, default pre-fill, type/pattern validation, live YAML preview, and optional file save.

### Configuration

Both modes support the same configuration options:

```bash
# Custom templates directory
claim-machinery-api --templates-dir /path/to/templates

# Custom profile (or disable with "")
claim-machinery-api --template-profile-path /path/to/profile.yaml

# Profile from HTTP URL (downloaded at startup)
claim-machinery-api --template-profile-path https://example.com/profile.yaml

# Environment variables
export TEMPLATES_DIR=/path/to/templates
export TEMPLATE_PROFILE_PATH=/path/to/profile.yaml        # single profile
export TEMPLATE_PROFILE_PATH=flux.yaml:crossplane.yaml    # multiple profiles (colon-separated)
export TEMPLATE_PROFILE_PATH=https://example.com/profile.yaml  # or HTTP URL
export ENABLE_TEMPLATES_DIR=true  # enable loading from templates directory
export RELOAD_INTERVAL=2m         # profile auto-reload interval (0 to disable)
export PORT=9090
export LOG_FORMAT=json   # default: text

# Homerun2 notifications (optional)
export ENABLE_HOMERUN=true
export HOMERUN_URL=https://pitcher.example.com
export HOMERUN_AUTH_TOKEN=your-bearer-token

# Order authentication (optional, see "Order authentication")
export AUTH_OIDC_ISSUER=https://zitadel.example.com
export AUTH_OIDC_AUDIENCE=123456789012345678   # ZITADEL project ID / client IDs
export AUTH_OIDC_CA_FILE=/etc/ssl/trust-bundle/ca.crt
export AUTH_ORDER_ROLES=portal-admin
export AUTH_TRUST_FORWARDED_USER=true          # UI order behind sthings-portal

# Order as PR (optional, needs the order auth above; see "Order as PR")
export GITHUB_DISPATCH_APP_ID=123456
export GITHUB_DISPATCH_INSTALLATION_ID=12345678
export GITHUB_DISPATCH_PRIVATE_KEY_FILE=/etc/github-app/private-key.pem
```

**Priority:** Flag > Environment Variable > Default

> **New in v0.6.0:** `TEMPLATE_PROFILE_PATH` supports HTTP/HTTPS URLs. The profile is downloaded at startup before parsing template entries. URLs with a port (e.g. `http://svc.ns:8080/profile.yaml`, `http://[::1]:8080/profile.yaml`) work in a colon-separated list too; the `:<port>` stays part of the URL.

> **Unreachable remote profile at startup:** if a profile URL cannot be fetched when the server starts (e.g. DNS not up yet after a CNI restart), the server does not exit. It starts with an empty catalog (also without the templates directory: the profile may pin some of its templates, #180), retries the profiles in the background (backoff 2s up to 30s), and starts the auto-reload watcher once they are loaded. Meanwhile `GET /ready` answers `503` and `GET /health` stays `200` with `"profiles":"pending"`, so use `/health` for liveness and `/ready` for readiness. Local-only profile paths that fail to load still stop the server.

> **Unreachable template URL:** a template URL in a profile that fails with a transient error (`429`, `5xx`, timeout, DNS error, refused or reset connection) gets 4 attempts (3 retries, waiting 1s, 2s, 4s); any other error, such as `404`, is final and not retried. All fetches of one load share a budget of 60s, so many unreachable URLs cannot hold up the start for minutes.
>
> - **Loaded once, kept on any error.** Template URLs are pinned, so a failing URL (rate limit, outage, deleted tag, misconfiguration, also `404`) does not mean the template changed. A template that was loaded once stays in the catalog with its last good content whatever the error (a `200` whose body does not parse as a template, e.g. an HTML error page, counts as a final error and does not replace it), and `GET /health` lists it under `staleTemplates` (URL → `template`, `error`, `since`, `nextTry` after a final error, `served: "last good content"`). It leaves the catalog only when the profile no longer names it.
> - **Never loaded, listed as missing.** A template that never loaded (remote, or a local file that does not exist) stays out of the catalog and is listed under `missingTemplates` (entry → last error, with the next try after a final error).
> - **Fetched again by the auto-reload.** On each tick without a profile change, the loader fetches only the failed entries whose backoff has passed; it sends no request for loaded entries or for entries still backing off. (The change check below is separate: it still fetches every entry on each tick, see #176.) After a transient error the loader fetches again on the next tick. After a final error the server waits 5 minutes, doubling with each further consecutive final error up to 1 hour. A reload after a profile change fetches every entry at once.
> - **Change detection.** A template URL that answers a final status counts with that status in the profile's change check: one `404` entry does not block detecting changes of the profile or its other templates, and an entry going from `200` to `404` (or back) triggers a reload that updates `staleTemplates`. A transient error in the change check counts as "no change" for that profile, so a rate limit causes no reload loop. A change whose reload fails is reloaded again on the next tick.
>
> `/health` and `/ready` stay `200`: one broken URL does not take the instance out of service.

<details>
<summary><strong>Template Profile</strong></summary>

Add additional templates via a profile file (merged with the templates directory):

```bash
cat <<EOF > profile.yaml
---
name: Crossplane Claims
templates:
  - https://raw.githubusercontent.com/stuttgart-things/kcl/refs/heads/main/crossplane/claim-xplane-volumeclaim/templates/volumeclaim-simple.yaml
  - /tmp/template123.yaml
EOF
```

The optional `name` field identifies the profile. If omitted, the filename is used (e.g. `profile` for `profile.yaml`).

A template entry can also be an object that attaches role profiles to the template, so a shared module template stays generic and the deployment keeps its own pins (#180):

```yaml
templates:
  - source: https://example.com/templates/bucket.yaml
    name: minio-bucket              # recommended: the template's metadata.name
    profiles:                       # replace the template's spec.profiles
      - roles: [developer]
        parameters:
          management_cluster: {enum: [cluster-a], default: cluster-a}
```

These deployment profiles **replace** the template's own `spec.profiles` and are checked by the same rules. An entry with profiles that fails for any reason (an unknown key, a failed fetch, a missing file, invalid embedded or deployment profiles) is listed under `missingTemplates` in `GET /health`, and its template is served from no source (templates dir, other profiles), never without its profiles; such templates are listed under `withheldTemplates` with the reason. Set the optional `name:` (the template's `metadata.name`, recommended): a failed entry then refuses that name right away; until its source was read once, an entry still holds back every template without deployment profiles (the name may be a typo). Invalid embedded profiles stay refused. A pinned copy is never replaced by an unpinned one of the same name; two different pins (compared exactly) refuse the name. While a remote profile is still pending at start, the catalog is empty. Served templates with deployment profiles are listed under `templatesWithDeploymentProfiles`. A change to them is picked up by the auto-reload. See [docs/template-spec.md](docs/template-spec.md#role-profiles-from-the-profile-file-180).

The profiles shipped in `profiles/` (and the built-in one of the kustomize artifact) list plain, pinned template URLs without role profiles. Role profiles belong in the deployment's own profile file, in the object form `{source, name, profiles}` (v0.45.0+). A template served as a plain URL entry without profiles gives non-admin roles in its `orderRoles` the full template, unless `AUTH_REQUIRE_ROLE_COVERAGE` is on: then it is admin-only.

```bash
export TEMPLATE_PROFILE_PATH=/absolute/path/to/profile.yaml
go run main.go
```

Or via CLI flag (overrides env):

```bash
go run main.go --template-profile-path /absolute/path/to/profile.yaml
```

Or as container:

```bash
docker run --rm \
  -v $PWD/tests/profile.yaml:/tmp/profile.yaml \
  -e TEMPLATE_PROFILE_PATH=/tmp/profile.yaml \
  -e TEMPLATES_DIR="/tmp" \
  -p 8080:8080 \
  ghcr.io/stuttgart-things/claim-machinery-api:v0.5.6
```

**Behavior:**
- Remote profile entries are fetched with retries on transient errors (4 attempts, 60s budget per load); a template that loaded once keeps its last good content on any fetch error (listed under `staleTemplates` in `GET /health`), one that never loaded is skipped with a warning and listed under `missingTemplates`; the auto-reload fetches failed entries again (next tick after a transient error, backoff from 5 minutes up to 1 hour after a final one)
- Templates from the profile and directory are merged; duplicates are deduplicated based on `metadata.name` (profile takes precedence)
- On startup, the API displays loaded sources and final template names
- Each template is tagged with its profile name in `metadata.profile` (visible in API responses)

</details>

<details>
<summary><strong>Multiple Template Profiles</strong></summary>

Organize templates by domain using multiple profile files. Separate profiles with colons (`:`) — similar to `PATH`:

```bash
export TEMPLATE_PROFILE_PATH=profiles/flux.yaml:profiles/crossplane.yaml:profiles/harvester.yaml
```

Each profile has its own `name`, `templates`, and optional `functions`:

```yaml
# profiles/flux.yaml
---
name: Flux Kustomizations
functions:
  - name: clusterbook-assign-ip
    type: http
    method: POST
    url: "${CLUSTERBOOK_URL}/api/v1/networks/${networkKey}/reserve"
    response:
      extract: "ip"
templates:
  - /path/to/flux-kustomization-clusterbook-app.yaml
  - /path/to/flux-kustomization-cert-manager-install.yaml
```

```yaml
# profiles/crossplane.yaml
---
name: Crossplane Claims
templates:
  - https://raw.githubusercontent.com/.../volumeclaim-simple.yaml
  - https://raw.githubusercontent.com/.../harborproject-simple.yaml
```

**Behavior:**
- All profiles are loaded and merged into a single template list
- Each template's API response includes `metadata.profile` (e.g. `"Flux Kustomizations"`)
- Templates with the same `metadata.name` across profiles: later profile wins
- Functions are merged across all profiles; duplicate function names cause a startup error
- Auto-reload watches all profile files for changes
- URLs in the path are handled correctly (`https://` colons are not treated as separators)

**API response with profile field:**

```json
{
  "metadata": {
    "name": "flux-kustomization-cert-manager-install",
    "title": "Flux Kustomization Cert-Manager",
    "tags": ["flux", "kustomization", "cert-manager"],
    "profile": "Flux Kustomizations"
  },
  "spec": { ... }
}
```

The `claims` CLI uses the `profile` field to group templates in interactive mode — users first select a profile, then a template within it.

</details>

<details>
<summary><strong>Request ID and Correlation</strong></summary>

- Incoming `X-Request-ID` header is preserved; otherwise the server generates an ID
- Response always includes the `X-Request-ID` header (CORS: exposed)
- Logs (text/JSON) include `requestId` for correlation
- On panics, the server returns JSON with `{"error":"internal server error","requestId":"..."}` and logs structured output

</details>

<details>
<summary><strong>Debug Mode</strong></summary>

Enable debug logging to see parameter processing:

```bash
DEBUG=1 go run main.go
```

</details>

<details>
<summary><strong>Homerun2 Notifications</strong></summary>

When enabled, the API sends a notification to [homerun2 omni-pitcher](https://stuttgart-things.github.io/homerun2-omni-pitcher/) on every successful claim order. This provides visibility into who ordered which resource.

**Enable:**

```bash
export ENABLE_HOMERUN=true
export HOMERUN_URL=https://pitcher.example.com
export HOMERUN_AUTH_TOKEN=your-bearer-token  # optional
```

Both `ENABLE_HOMERUN` and `HOMERUN_URL` must be set for notifications to fire. This lets you keep the URL configured while toggling notifications on/off.

**Example notification sent to pitcher:**

```json
{
  "title": "Claim Order: postgresql",
  "message": "Template 'PostgreSQL Database Claim' ordered successfully.\n\nParameters:\n  instanceClass: db.t3.medium\n  namespace: production",
  "severity": "success",
  "author": "jane.doe",
  "system": "claim-machinery-api",
  "tags": "claim-order,database,crossplane,postgresql",
  "artifacts": "oci://ghcr.io/stuttgart-things/claim-xplane-volumeclaim:0.1.1"
}
```

Notifications are sent asynchronously and never block the API response. On failure, a warning is logged but the order still succeeds.

</details>

## Development

<details>
<summary><strong>Testing</strong></summary>

```bash
go test ./...
```

Tests that render from an OCI source (`TestOrderClaim`, `TestRenderKCLFromOCI*`) need the `kcl` CLI on `PATH` and access to ghcr.io; without `kcl` they are skipped with that reason. CI runs all tests with `kcl` installed: `dagger call -m ./.dagger/claim-machinery-api test --src . --progress plain`.

</details>

<details>
<summary><strong>Legacy Test CLIs (tests/cli & tests/cli-api)</strong></summary>

> **Note:** These are legacy test tools. The integrated CLI via `claim-machinery-api render` is recommended.

Two interactive CLI tools are available in `/tests` for testing and development.

**Local KCL CLI (tests/cli):**

Renders templates directly using KCL (requires `kcl` CLI installed locally).

```bash
go build -o tests/cli/claim-cli ./tests/cli/
./tests/cli/claim-cli
```

**API-Connected CLI (tests/cli-api):**

Connects to the running API server - no local KCL required.

```bash
# Start API first
go run main.go server

# Then run CLI
go build -o tests/cli-api/claim-cli-api ./tests/cli-api/
./tests/cli-api/claim-cli-api
```

</details>

## CI/CD

<details>
<summary><strong>Dagger Build Pipeline</strong></summary>

This project uses [Dagger](https://dagger.io) for reproducible builds, tests, and container image creation.

**Available functions:**

| Function | Description |
|----------|-------------|
| `build-and-test` | Compile binary and run integration tests |
| `build` | Build Go binary only |
| `build-image` | Build container image with ko (with optional Trivy scanning) |
| `scan-image` | Scan container images for vulnerabilities |
| `lint` | Run Go linting |
| `test` | Run Go tests |

**Quick start:**

```bash
# Run tests
dagger call -m ./.dagger/claim-machinery-api build-and-test --src . --progress plain

# Build container image and push to ttl.sh
dagger call -m ./.dagger/claim-machinery-api build-image \
  --src . \
  --repo ttl.sh/claim-machinery-api-test \
  --push true \
  --scan true \
  --progress plain

# Scan existing image
dagger call -m ./.dagger/claim-machinery-api scan-image \
  --image-ref ttl.sh/my-app:latest \
  --severity "HIGH,CRITICAL" \
  export --path /tmp/scan-report.json
```

Full documentation: [.dagger/claim-machinery-api/README.md](.dagger/claim-machinery-api/README.md)

</details>

<details>
<summary><strong>Task Automation</strong></summary>

Common tasks are available via [Taskfile](https://taskfile.dev):

```bash
# Interactive task selector
task do

# Build and push image
task build-push-image

# Scan an image
task scan-image

# Run API locally
task run-local-go
```

See [Taskfile.yaml](Taskfile.yaml) for all available tasks.

</details>

## Deployment

The release pipeline publishes a kustomize base as an OCI artifact (`ghcr.io/stuttgart-things/claim-machinery-api-kustomize:<version>`) and a container image (`ghcr.io/stuttgart-things/claim-machinery-api:<version>`).

<details>
<summary><strong>Kustomize Overlay</strong></summary>

A kustomize overlay example is provided in `deployment/overlays/example/`. Pull the base and customize:

```bash
oras pull ghcr.io/stuttgart-things/claim-machinery-api-kustomize:v0.5.6 \
  -o deployment/kustomize-base

kubectl kustomize deployment/overlays/example/
```

</details>

<details>
<summary><strong>Flux (GitOps)</strong></summary>

A Flux app definition is available in the [stuttgart-things/flux](https://github.com/stuttgart-things/flux) repository at [`apps/claim-machinery-api/`](https://github.com/stuttgart-things/flux/tree/main/apps/claim-machinery-api). It uses a two-layer Flux reconciliation with `OCIRepository` + Flux `Kustomization` (not Helm) and Gateway API `HTTPRoute`.

**1. Create the GitRepository source:**

```yaml
apiVersion: source.toolkit.fluxcd.io/v1
kind: GitRepository
metadata:
  name: stuttgart-things-flux
  namespace: flux-system
spec:
  interval: 1m0s
  url: https://github.com/stuttgart-things/flux.git
  ref:
    tag: v1.1.0
```

**2. Create the Kustomization:**

```yaml
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: claim-machinery-api
  namespace: flux-system
spec:
  interval: 1h
  retryInterval: 1m
  timeout: 5m
  sourceRef:
    kind: GitRepository
    name: stuttgart-things-flux
  path: ./apps/claim-machinery-api
  prune: true
  wait: true
  postBuild:
    substitute:
      CLAIM_MACHINERY_API_NAMESPACE: claim-machinery
      CLAIM_MACHINERY_API_VERSION: v0.6.0
      GATEWAY_NAME: my-gateway
      GATEWAY_NAMESPACE: default
      HOSTNAME: claim-api
      DOMAIN: example.sthings-vsphere.labul.sva.de
      CLAIM_MACHINERY_PROFILE_PATH: /app/config/profile.yaml
      TEMPLATE_PROFILES: |
        templates:
          - https://raw.githubusercontent.com/stuttgart-things/kcl/refs/heads/main/crossplane/claim-xplane-volumeclaim/templates/volumeclaim-simple.yaml
          - https://raw.githubusercontent.com/stuttgart-things/kcl/refs/heads/main/crossplane/claim-xplane-harborproject/templates/harborproject-simple.yaml
```

| Variable | Default | Purpose |
|----------|---------|---------|
| `CLAIM_MACHINERY_API_NAMESPACE` | `claim-machinery` | Target namespace |
| `CLAIM_MACHINERY_API_VERSION` | `v0.6.0` | OCI tag + container image tag |
| `GATEWAY_NAME` | _(required)_ | Gateway parentRef name |
| `GATEWAY_NAMESPACE` | `default` | Gateway parentRef namespace |
| `HOSTNAME` | _(required)_ | HTTPRoute hostname prefix |
| `DOMAIN` | _(required)_ | HTTPRoute domain suffix |
| `TEMPLATE_PROFILES` | _(required)_ | Full profile.yaml content (template URL list) |
| `CLAIM_MACHINERY_PROFILE_PATH` | `/app/config/profile.yaml` | Override to external HTTP URL |

**How it works:** The outer Kustomization reads `./apps/claim-machinery-api` from the GitRepository, substitutes variables, and creates the Namespace + OCIRepository + inner Kustomization + HTTPRoute. The inner Kustomization (`release.yaml`) reconciles the OCI kustomize base from `ghcr.io/stuttgart-things/claim-machinery-api-kustomize`, patches out the Ingress (replaced by HTTPRoute), overrides the container image tag, and applies the resulting manifests.

</details>

## Documentation

| Document | Description |
|----------|-------------|
| [SPEC.md](./docs/SPEC.md) | Full technical specification |
| [ROADMAP.md](./docs/ROADMAP.md) | Project roadmap and tracking |
| [API Examples](./docs/api-examples.md) | API usage examples |
| [Template Schema](./docs/claim-template-schema.md) | Claim template specification |
| [CI/CD Pattern](./docs/CICD.md) | CI/CD pipeline stages, Dagger functions, Taskfile interface |
| [OpenAPI Spec](./docs/openapi.yaml) | OpenAPI / Swagger definition |

## License

Apache 2.0

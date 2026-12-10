# ClaimTemplate Specification

Complete specification for Claim Machinery API templates with all available fields and options.

## Template Structure

```yaml
apiVersion: resources.stuttgart-things.com/v1alpha1
kind: ClaimTemplate
metadata:
  name: <template-name>
  title: <human-readable-title>
  description: <template-description>
  tags:
    - <tag1>
    - <tag2>
spec:
  type: <resource-type>
  source: <oci-registry-path>
  tag: <version-tag>
  parameters:
    - <parameter-definitions>
```

## Metadata Fields

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | ✅ | Unique template identifier (lowercase, alphanumeric, hyphens) |
| `title` | string | ❌ | Human-readable template title |
| `description` | string | ❌ | Template purpose and functionality description |
| `tags` | array[string] | ❌ | Categorization and search tags |
| `profile` | string | ❌ | Profile name (injected at load time, not set in YAML). Indicates which profile file the template was loaded from. |

## Spec Fields

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `type` | string | ✅ | Resource type identifier |
| `source` | string | ✅ | OCI registry path for KCL module (e.g., `oci://ghcr.io/org/module`) |
| `tag` | string | ❌ | Version tag for the OCI module |
| `parameters` | array[Parameter] | ❌ | Template parameter definitions |
| `xr` | object | ❌ | `apiVersion` (group/version) and `kind` of the XR every render is |
| `usage` | string | ❌ | User-facing: how a consumer uses what the template renders (where it is, how to reach it, an example). Markdown with Go text/template placeholders `.order`, `.params`, `.xr`, `.live`, `.cluster` (others are refused at load); no secrets, only references. See README, "How to use what was ordered" |
| `platformUsage` | string | ❌ | Platform-facing (#200): XR, Composition, ProviderConfig, deletion policy, debugging. Same format, placeholders and load check as `usage`; served unchanged, not filtered by role |
| `orderRoles` | array[string] | ❌ | Roles of which the orderer needs one (with order auth) |
| `profiles` | array[RoleProfile] | ❌ | Role profiles narrowing the form per role; a profile file entry can replace them (see [Role Profiles from the Profile File](#role-profiles-from-the-profile-file-180)) |

## Parameter Fields

### Core Fields

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | ✅ | Parameter identifier (used in API calls and KCL rendering) |
| `title` | string | ✅ | Display label for UI forms |
| `description` | string | ❌ | Parameter explanation and usage guidance |
| `type` | string | ✅ | Data type: `string`, `integer`, `boolean`, `array` |
| `default` | any | ❌ | Default value (type must match `type` field) |
| `required` | boolean | ❌ | Whether parameter is mandatory (default: `false`) |

### Validation Fields

| Field | Type | Applies To | Description |
|-------|------|------------|-------------|
| `enum` | array[string] | string | List of allowed values (creates dropdown in UIs) |
| `pattern` | string | string | Regex pattern for validation |
| `minLength` | integer | string | Minimum string length |
| `maxLength` | integer | string | Maximum string length |

### UI Enhancement Fields

| Field | Type | Applies To | Description |
|-------|------|------------|-------------|
| `hidden` | boolean | all | Hide from UI forms, always use default value (platform-defined parameters) |
| `allowRandom` | boolean | enum fields | Add "🎲 Random" option to enum dropdowns for random selection |

### Condition Fields (#135)

| Field | Type | Example | Description |
|-------|------|---------|-------------|
| `showWhen` | map[string]array[string] | `{use_case: [dev]}` | Parameter applies only when every named parameter has one of the values; clients hide it otherwise, the API ignores a value sent for it |
| `enumWhen` | map[string]map[string]array[string] | `{use_case: {dev: [large, xlarge]}}` | Allowed values while the named parameter has that value; unlisted values keep `enum` |

Full rules: [claim-template-schema.md, Parameter Conditions](claim-template-schema.md#parameter-conditions).

### Identity Fields (order auth, #122)

Only with order auth on (`AUTH_OIDC_ISSUER`); without it they are ordinary
parameters. See README, "Who orders: identity-bound parameters".

| Field | Type | Where | Description |
|-------|------|-------|-------------|
| `identity` | `user` \| `owner` | parameter | `user`: set from the login, a different value is refused (400). `owner`: the login when empty, else the login or one of its groups (any value for an admin), otherwise 403 |
| `orderRoles` | array[string] | `spec` | Roles of which the orderer needs one for this template (besides `AUTH_ORDER_ROLES`); admins always may |

## Parameter Types

### string

```yaml
- name: vmName
  title: VM Name
  type: string
  required: true
  default: app-server
  pattern: "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
  description: "Name of the virtual machine"
```

### integer

```yaml
- name: count
  title: VM Count
  type: integer
  default: 1
  description: "Number of VMs to create"
```

### boolean

```yaml
- name: enableBackup
  title: Enable Backup
  type: boolean
  default: true
  description: "Enable automated backup"
```

### array

```yaml
- name: tags
  title: Tags
  type: array
  default:
    - production
    - web
  description: "Resource tags"
```

### enum (dropdown)

```yaml
- name: size
  title: T-Shirt Size
  type: string
  enum:
    - S
    - M
    - L
    - XL
  default: M
  description: "VM size preset"
```

## Special Features

### Hidden Parameters

Platform engineers can define infrastructure parameters that are **always hidden from users** and use pre-configured values:

```yaml
- name: datacenter
  title: Datacenter
  type: string
  required: true
  default: /LabUL/
  hidden: true
  description: "vSphere datacenter (LabUL)"
```

**Use cases:**
- Pre-configured infrastructure settings (datacenter, resource pools)
- Secret references (Terraform tfvars secret names)
- Provider configurations
- Internal routing parameters

### Allow Random Selection

For enum parameters, enable random selection from available options:

```yaml
- name: network
  title: Network
  type: string
  required: true
  default: /LabUL/network/MGMT-10.31.101
  enum:
    - /LabUL/network/MGMT-10.31.101
    - /LabUL/network/LAB-10.31.102
    - /LabUL/network/LAB-10.31.103
    - /LabUL/network/LAB-10.31.104
  description: "vSphere network in LabUL"
  allowRandom: true
```

**Behavior:**
- CLI tools add "🎲 Random" as first option in dropdown
- When selected, a random value from enum list is chosen
- Useful for load distribution, testing, or when specific choice doesn't matter

### Role Profiles from the Profile File (#180)

Role profiles (`spec.profiles`, see the README's *Role profiles*) narrow a
template's form per role. The values they pin (a cluster name, the GitOps
path orders go to, a provider config) usually belong to one deployment, not
to the shared module the template comes from. A deployment can therefore
attach profiles to a template entry in its profile file
(`TEMPLATE_PROFILE_PATH`), and the module template stays generic.

A template entry is either a plain string (a local path or URL, as before)
or an object with `source`, `profiles` and, recommended, `name`:

```yaml
templates:
  - https://example.com/templates/volumeclaim.yaml      # plain: the template's own spec.profiles
  - source: https://example.com/templates/bucket.yaml   # object form
    name: minio-bucket                                  # recommended: the template's metadata.name
    profiles:
      - roles: [developer]
        parameters:
          management_cluster: {enum: [cluster-a], default: cluster-a}
          source_path: {pattern: "^orders/dev-[a-z0-9-]+\\.yaml$"}
      - roles: ["*"]
        parameters:
          management_cluster: {fixed: cluster-a}
```

**Semantics:**
- **`name` (optional, recommended)** is the `metadata.name` the template must
  have. When the entry fails, that name is refused. Once the source was read
  once, a failure refuses only that name (and the name read), instead of the
  entry being *unresolved* (see below). Before the first read, a declared
  name may be a typo: the entry is refused under that name *and* unresolved.
  A template with another name is refused (both names).
- **Replace, no merge.** The entry's `profiles` replace the template's own
  `spec.profiles` completely. They apply in the list, the detail, orders
  (API, order as PR, UI) and `whoami` exactly like profiles in the template.
- An object entry without `profiles` (or with an empty list) keeps the
  template's own `spec.profiles`; it cannot remove them.
- **Same validation as in the template.** Every rule of `spec.profiles`
  applies (only narrow, known parameters, roles set, nothing after `"*"`).
  The object form is read strictly: an unknown key (e.g. `profile:`,
  `paramters:`, `enumm:`) is an error, never a silently dropped limit.
- **A failed entry is not served, fail-closed.** An entry with profiles
  that fails for any reason (it does not parse, e.g. an unknown key; its
  source cannot be fetched or read; the template does not load, e.g. its
  own `spec.profiles` are invalid; its deployment profiles are invalid) is
  logged and listed under `missingTemplates` in `GET /health`, and its
  template is served from **no** source: not from the templates directory,
  not from another profile, not from another entry, even one that pins it
  validly. A template never goes out without the profiles meant to narrow
  it. The other entries load as usual.
  - The template's name is read from the source itself (also when the
    template is invalid) or remembered from the last time the source was
    read.
  - When the name was never known and the entry has no `name` (a URL whose
    first fetch fails, a local file that is missing since the start), any
    template could be the one the entry narrows: the entry is *unresolved*.
    Until it loads once, only templates with deployment profiles are served;
    every other template is withheld. This is deliberately closed: one such
    entry empties the rest of the catalog until its source loads once.
  - Templates with deployment profiles from *other* entries are served
    meanwhile, with those entries' pins. If the unresolved entry was meant
    for one of them with different pins, that copy is served with the other
    entry's pins (narrowed, but not as this entry intended) until the entry
    loads; with `name` set, its name is refused right away and this cannot
    happen.
  - Deployment profiles do not rescue a template whose own `spec.profiles`
    are invalid: it stays refused (and in `invalidTemplates`).
  - `GET /health` lists every withheld template under `withheldTemplates`
    (name => `reason` `refused` or `unresolved`, and `detail`).
- **Copies of one template.** A copy with deployment profiles is never
  replaced by one without (from a later profile, e.g.
  `TEMPLATE_PROFILE_PATH=deploy.yaml:base.yaml`, a later plain entry or the
  templates directory): the pinned copy is served and a warning logged. Two
  copies with different deployment profiles refuse the name. The profiles
  are compared exactly: `parameters: {}` versus no `parameters`, another
  order of `roles`, or `1` versus `"1"` count as different and refuse the
  name. Give each template one entry.
- **Startup with a remote profile pending.** While a configured remote
  profile could not be fetched yet at start (`/ready` answers 503), the
  catalog is empty, also without the templates directory: the profile may
  pin some of its templates, which is not known yet.
- `GET /health` lists the served templates whose profiles come from the
  profile file under `templatesWithDeploymentProfiles` (sorted names); the
  log says the same at start and after every reload.
- **Auto-reload.** The profiles are part of the profile file, so changing
  them is a profile change: the next reload tick picks it up, like a change
  of the template list.

## Complete Example Template

Based on `vspherevm-labul.yaml`:

```yaml
---
apiVersion: resources.stuttgart-things.com/v1alpha1
kind: ClaimTemplate
metadata:
  name: labul
  title: vSphere VM - LabUL
  description: Creates a vSphere VM in the LabUL lab environment
  tags:
    - vsphere
    - vm
    - crossplane
    - terraform
    - labul
spec:
  type: vspherevm
  source: oci://ghcr.io/stuttgart-things/claim-xplane-vspherevm
  tag: 0.2.0
  parameters:
    # User-facing parameters
    - name: count
      title: VM Count
      type: integer
      default: 1
      description: "Number of VMs to create"

    - name: size
      title: T-Shirt Size
      type: string
      enum:
        - S
        - M
        - L
        - XL
        - XXL
      description: "VM size preset: S (2GB/32GB/2CPU), M (4GB/64GB/4CPU), L (8GB/128GB/8CPU), XL (16GB/256GB/16CPU), XXL (32GB/512GB/32CPU)"

    - name: name
      title: VM Name
      type: string
      required: true
      default: app-server
      pattern: "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
      description: "Name of the VM and claim resource"

    - name: network
      title: Network
      type: string
      required: true
      default: /LabUL/network/MGMT-10.31.101
      enum:
        - /LabUL/network/MGMT-10.31.101
        - /LabUL/network/LAB-10.31.102
        - /LabUL/network/LAB-10.31.103
        - /LabUL/network/LAB-10.31.104
      description: "vSphere network in LabUL"
      allowRandom: true

    - name: template
      title: VM Template
      type: string
      required: true
      default: sthings-u24
      enum:
        - sthings-u22
        - sthings-u24
      description: "vSphere VM template (Ubuntu 22.04 or 24.04)"

    - name: namespace
      title: Namespace
      type: string
      default: default
      description: "Kubernetes namespace for the claim"

    # Hidden platform parameters (infrastructure pre-configuration)
    - name: folderPath
      title: Folder Path
      type: string
      required: true
      default: /LabUL/vm/intc
      description: "vSphere folder path for the VM"
      hidden: true

    - name: datacenter
      title: Datacenter
      type: string
      required: true
      default: /LabUL/
      hidden: true
      description: "vSphere datacenter (LabUL)"

    - name: datastore
      title: Datastore
      type: string
      required: true
      default: /LabUL/datastore/UL-ESX-SAS-01
      hidden: true
      description: "vSphere datastore"

    - name: resourcePool
      title: Resource Pool
      type: string
      required: true
      default: /LabUL/host/Cluster-V6.7/Resources
      hidden: true
      description: "vSphere resource pool"

    - name: tfvarsSecretName
      title: TFVars Secret Name
      type: string
      required: true
      default: vsphere-tfvars-labul
      hidden: true
      description: "Name of the secret containing Terraform variables for LabUL"

    - name: tfvarsSecretNamespace
      title: TFVars Secret Namespace
      type: string
      default: crossplane-system
      hidden: true
      description: "Namespace of the Terraform variables secret"

    - name: tfvarsSecretKey
      title: TFVars Secret Key
      type: string
      default: terraform.tfvars
      hidden: true
      description: "Key in the secret containing Terraform variables"

    - name: providerRefName
      title: Provider Config Name
      type: string
      default: default
      hidden: true
      description: "Terraform provider config name"

    - name: providerRefKind
      title: Provider Config Kind
      type: string
      default: ClusterProviderConfig
      hidden: true
      description: "Terraform provider config kind"
```

## API Usage

### List Templates

```bash
curl http://localhost:8080/api/v1/claim-templates
```

### Get Template Details

```bash
curl http://localhost:8080/api/v1/claim-templates/labul
```

### Render Template (Order)

```bash
curl -X POST http://localhost:8080/api/v1/claim-templates/labul/order \
  -H "Content-Type: application/json" \
  -d '{"parameters":{"name":"test-vm","size":"M","network":"🎲 Random"}}'
```

## CLI Tools

Two interactive CLI tools support templates:

### Local KCL CLI

```bash
cd tests/cli
./claim-cli
```

Uses local KCL installation to render templates.

### API-Connected CLI

```bash
export CLAIM_API_URL=http://localhost:8080
cd tests/cli-api
./claim-cli-api
```

Calls API for template discovery and rendering.

Both CLIs:
- ✅ Skip hidden parameters automatically
- ✅ Show "🎲 Random" option for `allowRandom` enums
- ✅ Display forms with validation
- ✅ Generate default save paths: `/tmp/{templateName}-{resourceName}.yaml`

## Best Practices

### 1. Hidden Parameters

Use `hidden: true` for:
- Infrastructure configuration (datacenter, networks, resource pools)
- Secret references
- Provider configurations
- Parameters that shouldn't change per user

### 2. Random Selection

Use `allowRandom: true` for:
- Load balancing across multiple options
- Testing with varied configurations
- Parameters where specific choice doesn't impact functionality

### 3. Validation

Always add:
- `pattern` for strings with format requirements (DNS names, IPs, etc.)
- `enum` for constrained choices
- `required: true` for mandatory parameters
- Clear `description` for user guidance

### 4. Naming Conventions

- Template `name`: lowercase-with-hyphens
- Parameter `name`: camelCase or snake_case
- `title`: User-friendly display text
- `description`: Clear, actionable guidance

## Version History

| Version | Date | Changes |
|---------|------|---------|
| 0.5.0 | 2026-12-06 | Profile file entries in object form `{source, profiles}`: deployment profiles replace `spec.profiles` (#180) |
| 0.4.0 | 2026-11-11 | Added `showWhen` and `enumWhen`; API validates parameters (400 with fields) (#135) |
| 0.3.0 | 2026-03-19 | Added `profile` metadata field for multi-profile support |
| 0.2.0 | 2026-01-25 | Added `hidden` and `allowRandom` fields |
| 0.1.0 | 2026-01-09 | Initial specification |

#!/usr/bin/env python3
"""Every template a deployed profile serves is pinned to a released module.

A profile entry floating on `refs/heads/main` of stuttgart-things/kcl lets a
kcl merge go live on every claim-machinery-api within minutes (the profile
watcher re-hashes template URLs every RELOAD_INTERVAL), past any review here
or in the cluster repo (#153). So each entry must be

    https://raw.githubusercontent.com/stuttgart-things/kcl/<module>-<X.Y.Z>/<path>

-- the git tag kcl sets when it publishes ghcr.io/stuttgart-things/<module>:<X.Y.Z>
(kcl#413) -- and the template behind it must render that same package:
`spec.source: oci://ghcr.io/stuttgart-things/<module>`, `spec.tag: <X.Y.Z>`.
Branch refs, bare SHAs and local paths are refused; Renovate bumps the tags.

Checked: profiles/*.yaml and the built-in profile of the kustomize artifact
(tests/kcl-deploy-profile.yaml, key config.templateProfiles). Not checked:
tests/profile.yaml, the local `go run` default, never deployed.

An entry is a plain string or the object form with role profiles (#180):
`- source: <url>` (the key also quoted, or later in the object) or a one-line
`- {source: <url>, ...}`. A list item whose source cannot be read is a
problem, never skipped.

Usage: hack/check-profile-pins.py [--offline] [--self-test] [file...]
  --offline    only check the URL form, do not fetch the templates
  --self-test  check the entry parser against its built-in cases
"""
import re
import sys
import urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
DEFAULT = sorted((ROOT / "profiles").glob("*.yaml")) + [ROOT / "tests/kcl-deploy-profile.yaml"]

PINNED = re.compile(
    r"^https://raw\.githubusercontent\.com/stuttgart-things/kcl/"
    r"(?P<module>[a-z0-9]+(?:-[a-z0-9]+)*?)-(?P<version>\d+\.\d+\.\d+)/"
    r"(?P<path>[^\s#]+\.ya?ml)$")
# The template lists: `templates:` (and its accepted misspelling
# `tenplates:`) in profiles, `config.templateProfiles:` in the built-in one.
LIST_KEY = re.compile(r"^(templates|tenplates|config\.templateProfiles):\s*(#.*)?$")
# An item of the list, at the list's own indent (the first item's); lists
# nested deeper (roles, enums in profiles) are not items.
ITEM = re.compile(r"^(?P<indent>\s*)-(?:\s+(?P<rest>.*)|$)")
# A `source` key, also quoted, in block form (`source: <url>`) ...
SOURCE_KEY = re.compile(r"""^(?P<q>["']?)source(?P=q)\s*:\s+(?P<value>\S+)$""")
# ... or inside a one-line flow mapping (`{source: <url>, profiles: [...]}`).
FLOW_SOURCE = re.compile(r"""[{,]\s*(?P<q>["']?)source(?P=q)\s*:\s*(?P<value>[^,}\s]+)""")
# Any other key opening an object item (`profiles:`), whose source follows.
OTHER_KEY = re.compile(r"""^(?P<q>["']?)[A-Za-z_][\w-]*(?P=q)\s*:(\s.*)?$""")
SCALAR = re.compile(r"""^(?P<value>"[^"]*"|'[^']*'|[^\s"'{\[#&*!|>][^\s#]*)$""")


def uncomment(text):
    """text without a trailing ` # comment` (not a `#` inside a URL)."""
    return re.split(r"\s+#", text, maxsplit=1)[0].strip()


def unquote(v):
    return v[1:-1] if len(v) >= 2 and v[0] == v[-1] and v[0] in "\"'" else v


def entries(path):
    """([(line, value)], [(line, problem)]) of the template lists in a profile
    file. Fails closed: a list item whose source it cannot read is a problem,
    never skipped (#180)."""
    return parse(path.read_text())


def parse(text):
    out, problems = [], []
    inside, indent, item = False, None, None  # item: [line, has source]

    def close():
        if item and not item[1]:
            problems.append((item[0], "list item without a readable source (forms: "
                             "`- <url>`, `- source: <url>`, `- {source: <url>, ...}`)"))

    for n, line in enumerate(text.splitlines(), 1):
        if LIST_KEY.match(line):
            close()
            inside, indent, item = True, None, None
            continue
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        # a column-0 `- ` item belongs to the list (YAML allows the list at
        # the key's own indent); any other column-0 line is the next key
        if inside and re.match(r"^\S", line) and not re.match(r"^-(\s|$)", line):
            close()
            inside, item = False, None  # next top-level key
        if not inside:
            continue
        it = ITEM.match(line)
        if it and indent in (None, len(it["indent"])):
            close()
            indent = len(it["indent"])
            item = [n, False]
            rest = uncomment(it["rest"] or "")
            if not rest:
                pass  # a bare `-`: an object item whose source follows
            elif rest.startswith("{"):
                m = FLOW_SOURCE.search(rest)
                if not rest.endswith("}") or not m:
                    problems.append((n, f"cannot read flow item {rest!r} (one line with a source)"))
                    item[1] = True  # reported already
                    continue
                out.append((n, unquote(m["value"])))
                item[1] = True
            elif m := SOURCE_KEY.match(rest):
                out.append((n, unquote(m["value"])))
                item[1] = True
            elif OTHER_KEY.match(rest):
                pass  # an object item whose source follows
            elif m := SCALAR.match(rest):
                out.append((n, unquote(m["value"])))
                item[1] = True
            else:
                problems.append((n, f"cannot read list item {rest!r}"))
                item[1] = True
            continue
        if item is not None and indent is not None:
            ind = len(line) - len(line.lstrip())
            body = uncomment(line.strip())
            if ind == indent + 2 and (m := SOURCE_KEY.match(body)):
                if item[1]:
                    problems.append((n, "second source in one list item"))
                else:
                    out.append((n, unquote(m["value"])))
                    item[1] = True
            elif ind <= indent:
                problems.append((n, f"cannot read line {body!r} in the template list"))
    close()
    return out, problems


SELF_TEST = [
    # (profile text, expected values, expected problem count)
    ("templates:\n  - https://a/x.yaml\n  - \"https://a/q.yaml\"\n", ["https://a/x.yaml", "https://a/q.yaml"], 0),
    ("templates:\n  - source: https://a/b.yaml\n    profiles:\n      - roles:\n          - dev\n", ["https://a/b.yaml"], 0),
    ("templates:\n  - profiles: []\n    source: https://a/c.yaml\n", ["https://a/c.yaml"], 0),
    ("templates:\n  - {source: https://a/d.yaml, profiles: []}\n", ["https://a/d.yaml"], 0),
    ("templates:\n  - \"source\": https://a/e.yaml\n  - 'source': 'https://a/f.yaml'\n", ["https://a/e.yaml", "https://a/f.yaml"], 0),
    ("templates:\n  - source: https://a/g.yaml  # pinned\n  - https://a/h.yaml # c\n", ["https://a/g.yaml", "https://a/h.yaml"], 0),
    ("tenplates:\n  - source: https://a/i.yaml\n", ["https://a/i.yaml"], 0),
    ("config.templateProfiles:\n    - https://a/j.yaml\nother: 1\n", ["https://a/j.yaml"], 0),
    ("templates:\n- https://a/n.yaml\n- source: https://a/o.yaml\n  profiles: []\nother: 1\n", ["https://a/n.yaml", "https://a/o.yaml"], 0),
    ("templates:\n- profiles: []\n  source: https://a/p.yaml\n", ["https://a/p.yaml"], 0),
    ("templates:\n  -\n    source: https://a/q.yaml\n    profiles: []\n  - https://a/r.yaml\n", ["https://a/q.yaml", "https://a/r.yaml"], 0),
    ("templates:\n-\n  source: https://a/s.yaml\n", ["https://a/s.yaml"], 0),
    # fail closed
    ("templates:\n  -\n    profiles: []\n", [], 1),
    ("templates:\n- profiles: []\nother: 1\n", [], 1),
    ("templates:\n  - profiles: []\n", [], 1),
    ("templates:\n  - {profiles: []}\n", [], 1),
    ("templates:\n  - {source: https://a/k.yaml,\n     profiles: []}\n", [], 1),
    ("templates:\n  - [a, b]\n", [], 1),
    ("templates:\n  - source: https://a/l.yaml\n    source: https://a/m.yaml\n", ["https://a/l.yaml"], 1),
]


def self_test():
    bad = 0
    for text, want, nprob in SELF_TEST:
        got, problems = parse(text)
        if [v for _, v in got] != want or len(problems) != nprob:
            bad += 1
            print(f"SELF-TEST FAIL {text!r}: got {got} {problems}", file=sys.stderr)
    print(f"self-test: {len(SELF_TEST) - bad}/{len(SELF_TEST)} ok")
    return 1 if bad else 0


def spec_of(url):
    """(spec.source, spec.tag) of the ClaimTemplate at url."""
    with urllib.request.urlopen(url, timeout=20) as r:
        text = r.read().decode()
    spec = text.split("\nspec:", 1)[-1]
    src = re.search(r"^\s+source:\s*[\"']?([^\"'\s]+)", spec, re.M)
    tag = re.search(r"^\s+tag:\s*[\"']?([^\"'\s]+)", spec, re.M)
    return (src.group(1) if src else None, tag.group(1) if tag else None)


def main(argv):
    if "--self-test" in argv:
        return self_test()
    offline = "--offline" in argv
    files = [Path(a) for a in argv if a != "--offline"] or DEFAULT
    fail, ok = [], 0
    for f in files:
        rel = f.resolve().relative_to(ROOT) if f.resolve().is_relative_to(ROOT) else f
        found, problems = entries(f)
        for n, why in problems:
            fail.append(f"{rel}:{n}: {why}")
        if not found and not problems:
            fail.append(f"{rel}: no template entries found")
        for n, url in found:
            where = f"{rel}:{n}"
            m = PINNED.match(url)
            if not m:
                fail.append(f"{where}: {url} is not pinned to a kcl module tag "
                            "(…/kcl/<module>-<X.Y.Z>/<path>)")
                continue
            module, version = m["module"], m["version"]
            if f"/{module}/templates/" not in f"/{m['path']}":
                fail.append(f"{where}: tag {module}-{version} does not belong to {m['path']}")
                continue
            if not offline:
                try:
                    src, tag = spec_of(url)
                except Exception as e:  # noqa: BLE001 -- report, keep checking
                    fail.append(f"{where}: cannot fetch {url}: {e}")
                    continue
                want = f"oci://ghcr.io/stuttgart-things/{module}"
                if src != want:
                    fail.append(f"{where}: spec.source {src} != {want}")
                if tag != version:
                    fail.append(f"{where}: spec.tag {tag} != {version} (the ref's version)")
            ok += 1
    for line in fail:
        print(f"FAIL {line}", file=sys.stderr)
    print(f"{ok} pinned template entr{'y' if ok == 1 else 'ies'} in {len(files)} file(s)"
          f"{' (offline)' if offline else ''}, {len(fail)} problem(s)")
    return 1 if fail else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))

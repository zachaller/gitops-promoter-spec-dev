#!/usr/bin/env python3
"""Regenerate implementations/rust/crates/core/schemas/<Kind>.json from the CRDs in specs/crds and
conformance/testdata/crds (the stored version's openAPIV3Schema without documentation and validation-only keywords, as compact JSON
with sorted keys). The Rust implementation embeds them to give objects their Go field names (TPL-7).

Usage: hack/gen-rust-schemas.py [--check]
With --check, exit 1 if any schema file differs from what would be generated."""
import glob, json, os, sys
import yaml

root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
out_dir = os.path.join(root, "implementations", "rust", "crates", "core", "schemas")
check = "--check" in sys.argv[1:]
# Keywords that only document or validate; the implementation needs the shape alone.
DROP = {"description", "maxItems", "maxLength", "maxProperties", "minItems", "minLength", "minProperties",
        "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf", "pattern",
        "uniqueItems", "x-kubernetes-validations"}


def strip(schema):
    """Drop DROP keywords from a schema object, leaving the names of its properties alone."""
    if isinstance(schema, list):
        return [strip(s) for s in schema]
    if not isinstance(schema, dict):
        return schema
    out = {}
    for k, v in schema.items():
        if k in DROP:
            continue
        if k == "properties" and isinstance(v, dict):
            out[k] = {name: strip(sub) for name, sub in v.items()}
        elif k == "externalDocs" and isinstance(v, dict):
            out[k] = {kk: vv for kk, vv in v.items() if kk != "description"}
        else:
            out[k] = strip(v)
    return out

stale = []
for path in sorted(glob.glob(os.path.join(root, "specs", "crds", "*.yaml"))
                   + glob.glob(os.path.join(root, "conformance", "testdata", "crds", "*.yaml"))):
    with open(path) as f:
        for doc in yaml.safe_load_all(f):
            if not doc or doc.get("kind") != "CustomResourceDefinition":
                continue
            kind = doc["spec"]["names"]["kind"]
            target = os.path.join(out_dir, kind + ".json")
            version = next(v for v in doc["spec"]["versions"] if v.get("storage"))
            text = json.dumps(strip(version["schema"]["openAPIV3Schema"]), sort_keys=True, separators=(",", ":"))
            old = open(target).read() if os.path.exists(target) else None
            if old is not None and old.rstrip("\n") == text:
                continue
            stale.append(os.path.relpath(target, root))
            if not check:
                with open(target, "w") as f:
                    f.write(text)
if check and stale:
    print("stale Rust CRD schemas (run hack/gen-rust-schemas.py):\n  " + "\n  ".join(stale), file=sys.stderr)
    sys.exit(1)

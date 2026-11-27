#!/usr/bin/env python3
"""Validates the sample LLMDeployments against the CRD's schema.

The API server validates custom resources with the CRD's OpenAPI schema,
which is close to JSON Schema. This runs the same check offline: every file
in config/samples must pass, every file in config/samples/invalid must fail.
CEL rules (x-kubernetes-validations) are not evaluated here; the Go tests
cover the same constraints in api.Validate.
"""
import pathlib
import sys

import jsonschema
import yaml

root = pathlib.Path(__file__).resolve().parent.parent
crd = yaml.safe_load((root / "config/crd/llmdeployments.yaml").read_text())
schema = crd["spec"]["versions"][0]["schema"]["openAPIV3Schema"]


def strict(s):
    """Structural schemas prune unknown fields; reject them instead, so a
    typo in a sample fails here rather than vanishing on the server."""
    if isinstance(s, dict):
        s = {k: strict(v) for k, v in s.items() if not k.startswith("x-kubernetes-")}
        if s.get("type") == "object" and "properties" in s and s is not schema:
            s.setdefault("additionalProperties", False)
        return s
    if isinstance(s, list):
        return [strict(v) for v in s]
    return s


spec_schema = strict(schema["properties"]["spec"])
failed = False
for path in sorted((root / "config/samples").glob("*.yaml")):
    for doc in yaml.safe_load_all(path.read_text()):
        if doc.get("kind") != "LLMDeployment":
            continue
        try:
            jsonschema.validate(doc["spec"], spec_schema)
            print(f"ok       {path.relative_to(root)}")
        except jsonschema.ValidationError as e:
            print(f"INVALID  {path.relative_to(root)}: {e.message}")
            failed = True
for path in sorted((root / "config/samples/invalid").glob("*.yaml")):
    doc = yaml.safe_load(path.read_text())
    try:
        jsonschema.validate(doc["spec"], spec_schema)
        print(f"ACCEPTED {path.relative_to(root)}: should have been rejected")
        failed = True
    except jsonschema.ValidationError as e:
        print(f"rejected {path.relative_to(root)}: {e.message}")
sys.exit(1 if failed else 0)

#!/usr/bin/env python3
# Copyright Mykola Marzhan 2025, 2026
# SPDX-License-Identifier: Apache-2.0
#
# Convert Kubernetes CRDs into JSON schemas consumable by kubeconform.
# Each CRD spec version becomes one file named <kind>_<version>.json
# under --output.
#
# Derived from:
# https://github.com/yannh/kubeconform/blob/master/scripts/openapi2jsonschema.py
import argparse
import json
import os
import sys

import yaml


def write_schema(out_dir: str, kind: str, group: str, version: str, schema: dict) -> str:
    fname = f"{kind.lower()}_{version}.json"
    path = os.path.join(out_dir, fname)
    schema = dict(schema)
    schema["$schema"] = "http://json-schema.org/schema#"
    schema["type"] = "object"
    schema["x-kubernetes-group-version-kind"] = [
        {"group": group, "kind": kind, "version": version}
    ]
    with open(path, "w") as fh:
        json.dump(schema, fh, indent=2)
    return path


def convert(crd_path: str, out_dir: str) -> None:
    with open(crd_path) as fh:
        crd = yaml.safe_load(fh)
    if crd.get("kind") != "CustomResourceDefinition":
        return
    spec = crd["spec"]
    group = spec["group"]
    kind = spec["names"]["kind"]
    for version in spec.get("versions", []):
        schema = version.get("schema", {}).get("openAPIV3Schema", {})
        if not schema:
            continue
        path = write_schema(out_dir, kind, group, version["name"], schema)
        print(f"wrote {path}")


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("crd", nargs="+", help="CRD YAML file(s) to convert")
    parser.add_argument("--output", required=True, help="Output directory")
    args = parser.parse_args()
    os.makedirs(args.output, exist_ok=True)
    for crd in args.crd:
        convert(crd, args.output)
    return 0


if __name__ == "__main__":
    sys.exit(main())

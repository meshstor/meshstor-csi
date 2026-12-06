#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0
 
set -euo pipefail
 
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
 
# Only the module's own Go code: the repository root also holds docs/ and
# .worktrees/, whose files are not this checkout's to rewrite.
files=$(find "${SCRIPT_DIR}"/../{api,cmd,hack,internal,pkg,test} -type f -name "*.go")
 
for file in $files; do
    # Collect rbac tags after the import line
    import_line=$(grep -n '^import' "$file" | head -1 | cut -d: -f1 || true)
    if [[ -z "$import_line" ]]; then
        continue
    fi
 
    package_line=$(grep -n '^package ' "$file" | head -1 | cut -d: -f1 || true)
    if [[ -z "$package_line" ]]; then
        continue
    fi
 
    # Extract unique sorted tags from after the import block
    tags=$(tail -n +"$import_line" "$file" | grep '// +kubebuilder:rbac:' | sort -u || true)
    if [[ -z "$tags" ]]; then
        continue
    fi
 
    # Remove previously added rbac tags and blank lines between package and import
    # Keep everything up to and including the package line, then skip to import
    head_part=$(head -n "$package_line" "$file")
    tail_part=$(tail -n +"$import_line" "$file")
 
    # Reconstruct the file
    {
        echo "$head_part"
        echo ""
        echo "$tags"
        echo ""
        echo "$tail_part"
    } > "$file"
done

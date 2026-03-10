#!/usr/bin/env bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0


set -euo pipefail

# git config filter.nocommit.clean "./hack/git-nocommit-filter.sh"
# git config filter.nocommit.smudge cat

skip_image_pull_secrets=0
image_pull_secrets_indent=0
skip_node_selector=0
node_selector_indent=0

parse_line() {
    local line="$1"

    if [[ "$line" =~ ^([[:space:]]*)(\#([[:space:]]*))?(.*)$ ]]; then
        local leading_space="${BASH_REMATCH[1]}"
        local comment_space="${BASH_REMATCH[3]-}"

        parsed_indent=$((${#leading_space} + ${#comment_space}))
        parsed_content="${BASH_REMATCH[4]}"
        return
    fi

    parsed_indent=0
    parsed_content="$line"
}

while IFS= read -r line || [[ -n "$line" ]]; do
    if [[ "$line" =~ \#[[:space:]]*nocommit[[:space:]]*$ ]]; then
        continue
    fi

    parse_line "$line"

    if (( !skip_image_pull_secrets )) && [[ "$parsed_content" =~ ^imagePullSecrets:[[:space:]]*$ ]]; then
        skip_image_pull_secrets=1
        image_pull_secrets_indent=$parsed_indent
        continue
    fi

    if (( !skip_node_selector )) && [[ "$parsed_content" =~ ^nodeSelector:[[:space:]]*$ ]]; then
        skip_node_selector=1
        node_selector_indent=$parsed_indent
        continue
    fi

    if (( skip_image_pull_secrets )); then
        if [[ -z "${parsed_content//[[:space:]]/}" ]]; then
            continue
        fi

        if (( parsed_indent > image_pull_secrets_indent )); then
            continue
        fi

        skip_image_pull_secrets=0
    fi

    if (( skip_node_selector )); then
        if [[ -z "${parsed_content//[[:space:]]/}" ]]; then
            continue
        fi

        if (( parsed_indent > node_selector_indent )); then
            continue
        fi

        skip_node_selector=0
    fi

    printf '%s\n' "$line"
done

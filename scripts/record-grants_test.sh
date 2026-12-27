#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2025-2026 eshu-hq

set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo_root="$(cd "${script_dir}/.." && pwd)"

manifest_version="$(awk '/^  version:/ { print $2; exit }' "${repo_root}/manifest.yaml")"
if [[ -z "${manifest_version}" ]]; then
  echo "FAIL: could not read metadata.version from manifest.yaml" >&2
  exit 1
fi

tmp_dir="$(mktemp -d)"
trap 'rm -rf "${tmp_dir}"' EXIT

cat > "${tmp_dir}/fake-eshu" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "${FAKE_ESHU_LOG}"
EOF
chmod +x "${tmp_dir}/fake-eshu"

FAKE_ESHU_LOG="${tmp_dir}/calls.log" \
  COMPONENT_HOME="${tmp_dir}" \
  ESHU="${tmp_dir}/fake-eshu" \
  bash "${script_dir}/record-grants.sh"

if ! grep -q -- "--version ${manifest_version}" "${tmp_dir}/calls.log"; then
  echo "FAIL: record-grants.sh default version does not match manifest.yaml (${manifest_version})" >&2
  cat "${tmp_dir}/calls.log" >&2
  exit 1
fi

echo "PASS: record-grants.sh default version matches manifest.yaml (${manifest_version})"

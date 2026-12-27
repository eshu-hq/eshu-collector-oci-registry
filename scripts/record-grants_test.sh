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

cat > "${tmp_dir}/fake-eshu" <<'INNER'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "${FAKE_ESHU_LOG}"
INNER
chmod +x "${tmp_dir}/fake-eshu"

FAKE_ESHU_LOG="${tmp_dir}/calls.log" \
  COMPONENT_HOME="${tmp_dir}" \
  ESHU="${tmp_dir}/fake-eshu" \
  bash "${script_dir}/record-grants.sh"

line_count=0
while IFS= read -r line; do
  line_count=$((line_count + 1))
  matched="$(awk -v want="${manifest_version}" '{
    for (i = 1; i < NF; i++) {
      if ($i == "--version" && $(i + 1) == want) {
        print "ok"
        exit
      }
    }
  }' <<< "${line}")"
  if [[ "${matched}" != "ok" ]]; then
    echo "FAIL: call line ${line_count} did not pass exact --version ${manifest_version}: ${line}" >&2
    exit 1
  fi
done < "${tmp_dir}/calls.log"

if [[ "${line_count}" -eq 0 ]]; then
  echo "FAIL: record-grants.sh made zero calls" >&2
  exit 1
fi

if ! grep -Fq "\"version\": \"${manifest_version}\"" "${repo_root}/grant.example.json"; then
  echo "FAIL: grant.example.json missing version ${manifest_version}" >&2
  exit 1
fi

echo "PASS: all ${line_count} record-grants.sh calls match exact --version ${manifest_version}"

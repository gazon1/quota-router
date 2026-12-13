#!/usr/bin/env bash
# Decide whether the artifact of this run can differ from the published one.
#
# The gate of the publication answers whether this run may publish: only a
# merge into main publishes. This script answers the second question: can
# the artifact of this run differ from the published one? A merge that
# changes none of the sources of the image publishes nothing, so the
# published digest and its proof stay as they are and the deployment pin
# does not move for a change that cannot change the artifact.
#
# The sources of the image are the pinned upstream commit, the build of the
# gateway (the Dockerfile and the base images it names) and the hook
# sources of this repository, and the generated configuration of the
# gateway. Nothing else decides what the image contains.
#
# The published artifact is the build of the commit that the pin records:
# deploy/bifrost-image.env names it. The sources of that commit and the
# sources of the current commit are compared, so a change that cancels
# another change is seen for what it is: no change of the artifact.
#
# The script writes the answer to the output of the step:
#
#   publish=true   the artifact can change, the run may publish
#   publish=false  the artifact cannot change, the run publishes nothing
set -eu

output=${GITHUB_OUTPUT:-/dev/stdout}
pin=deploy/bifrost-image.env
sources=(
  deploy/bifrost-spike/bifrost-source.lock
  deploy/bifrost-spike/Dockerfile.embedded
  deploy/bifrost-spike/embedded
  deploy/bifrost-config.json
)

# The script is run from the root of the repository: it reads the pin and
# the sources of the image of the repository.
root=$(cd "$(dirname "$0")/../.." && pwd)
cd "$root"

published=$(sed -n 's/^BIFROST_SOURCE_COMMIT=//p' "$pin" | tr -d '[:space:]')

publish=true
if [ -z "$published" ]; then
  echo "$pin names no source commit: the artifact of the run may differ from the published one"
elif ! git cat-file -e "$published^{commit}" 2>/dev/null; then
  echo "the source commit $published of the published artifact is unknown here: the artifact may differ from it"
elif git diff --quiet "$published" HEAD -- "${sources[@]}"; then
  # The sources of the image are the ones of the published artifact: the
  # build of this run is the build of the published one, byte for byte.
  publish=false
  echo "the sources of the image are the ones of the published artifact ($published)"
fi

echo "publish=$publish" >> "$output"

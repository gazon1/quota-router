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
# The sources of the image are every input of the build:
#
#   deploy/bifrost-spike/bifrost-source.lock
#       the pinned upstream commit: the content of the gateway and of the UI
#       comes from it, and a commit cannot move;
#   deploy/bifrost-spike/Dockerfile.embedded
#       the build itself: the stages, the base images (named by their
#       digest), the arguments, the packages and the commands;
#   deploy/bifrost-spike/embedded
#       the hook sources of this repository and the patch that registers them
#       in the upstream. The tests of the hook are part of it as well: the
#       build runs them, so they are an input of the build and not a
#       decoration of it;
#   deploy/bifrost-config.json
#       the configuration the gateway runs;
#   .github/workflows/bifrost-image.yml
#       the parameters of the build: the context, the build arguments, the
#       platforms, the settings of BuildKit, the provenance and the SBOM.
#       A change of the workflow can change the bytes of the artifact even
#       when no file of the build changes, so the workflow is a source of the
#       image and not a decoration of the publication.
#
# Everything else is not a source of the image: the documentation of this
# repository, its tests and the files of the repository that the build never
# reads. A change of those files cannot change the artifact, so it publishes
# nothing.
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
  .github/workflows/bifrost-image.yml
)

# The script is run from the root of the repository: it reads the pin and
# the sources of the image of the repository.
root=$(cd "$(dirname "$0")/../.." && pwd)
cd "$root"

# The pin names the commit of the source of the published artifact. A pin
# that is not there names no commit, and a commit that cannot be read names
# no commit either: both mean that the artifact of the run may differ from
# the published one, and both publish.
if [ -f "$pin" ]; then
  published=$(sed -n 's/^BIFROST_SOURCE_COMMIT=//p' "$pin" | tr -d '[:space:]')
else
  published=""
fi

publish=true
if [ -z "$published" ]; then
  echo "$pin names no source commit: the artifact of the run may differ from the published one"
elif ! git cat-file -e "$published^{commit}" 2>/dev/null; then
  echo "the source commit $published of the published artifact is unknown here: the artifact may differ from it"
elif ! git rev-parse --verify --quiet HEAD >/dev/null; then
  echo "the checkout of this run has no commit of its own: the artifact may differ from the published one"
elif git diff --quiet "$published" HEAD -- "${sources[@]}"; then
  # The sources of the image are the ones of the published artifact: the
  # build of this run is the build of the published one, byte for byte.
  publish=false
  echo "the sources of the image are the ones of the published artifact ($published)"
fi

echo "publish=$publish" >> "$output"

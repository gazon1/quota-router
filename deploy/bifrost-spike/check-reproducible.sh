#!/usr/bin/env bash
# Prove that the image is a function of its source: two builds of one commit
# produce the same digest.
#
# A published digest is the digest of its source, so the source can be
# rebuilt, audited and compared. The build is reproducible when the
# timestamps of the layers are rewritten to the epoch of the build and the
# binary carries no stamp of the checkout: the proof builds the image twice,
# without a cache, and compares the digests of the two manifests. A source
# that yields two digests is not a source that can be rebuilt.
#
# The script takes the checkout of the pinned upstream source and the
# context of the hook sources:
#
#   check-reproducible.sh /tmp/bifrost deploy/bifrost-spike
#
# It writes the digest of the build to the output of the step:
#
#   digest=sha256:<64 hex>
#
# The build needs a builder that can write an OCI archive (the builder of the
# workflow is one): the digest of the proof is the digest of the manifest of
# the image, and the manifest of the registry is built from the same bytes.
set -eu

source=${1:?the checkout of the pinned upstream source is missing}
quota=${2:?the context of the hook sources is missing}
output=${GITHUB_OUTPUT:-/dev/stdout}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# digest_of reads the digest of the manifest of an OCI archive.
digest_of() {
  tar -xOf "$1" index.json \
    | tr ',' '\n' \
    | grep -m1 '"digest"' \
    | sed 's/.*"sha256:/sha256:/; s/".*//'
}

# The build of the proof is the build of the publication: the same context,
# the same Dockerfile and the same epoch, without a cache, so that the two
# builds cannot share a layer.
build() {
  docker buildx build \
    --no-cache \
    --output "type=oci,dest=$1,rewrite-timestamp=true" \
    --build-context "quota=$quota" \
    -f "$quota/Dockerfile.embedded" \
    "$source" >/dev/null
}

build "$work/first.tar"
build "$work/second.tar"

first=$(digest_of "$work/first.tar")
second=$(digest_of "$work/second.tar")
if [ -z "$first" ] || [ -z "$second" ]; then
  echo "the build of the proof reported no digest of the manifest" >&2
  exit 1
fi
if [ "$first" != "$second" ]; then
  echo "two builds of one commit produced two digests: $first and $second" >&2
  echo "the image is not a function of its source" >&2
  exit 1
fi

echo "two builds of one commit produced the same digest: $first"
echo "digest=$first" >> "$output"

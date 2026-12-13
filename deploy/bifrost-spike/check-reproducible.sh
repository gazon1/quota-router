#!/usr/bin/env bash
# Prove that the image is a function of its source: two builds of one commit
# produce the same digest.
#
# A published digest is the digest of its source, so the source can be
# rebuilt, audited and compared. The proof builds the image twice, without a
# cache, and compares the digests of the two manifests. A source that yields
# two digests is not a source that can be rebuilt.
#
# The property the proof proves is a property of this environment: two builds
# of one commit in the same runner produce the same manifest. The proof does
# not promise that the same commit yields the same bytes on another machine
# in another year: the packages of the base image come from a network index
# that moves, and a proof that promised that would be a promise nobody can
# keep. What the proof keeps is the part this repository controls: the
# timestamps of the layers are rewritten, the binary carries no stamp of the
# checkout, and the digest that is published is the digest of the bytes that
# were built.
#
# The digest that is compared is the digest of the manifest of the image and
# not the digest of the index: the index carries the attestations of the
# build, and the attestations carry the moment of the build. The index is
# read by the parser of the repository, the same parser that reads the index
# of the registry when the publication names its artifact, so the digest of
# the proof is the digest the deployment pins.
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
# workflow is one).
set -eu

source=${1:?the checkout of the pinned upstream source is missing}
quota=${2:?the context of the hook sources is missing}
output=${GITHUB_OUTPUT:-/dev/stdout}
root=$(cd "$(dirname "$0")/../.." && pwd)
parser="$root/deploy/bifrost-spike/manifest-digest.py"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# digest_of reads the digest of the manifest of the image out of an OCI
# archive. The index of the archive is read by the parser of the repository:
# the structure of an index is not read with a text search, because a text
# search takes the first digest it finds and the first digest of an index is
# not necessarily the digest of the image.
digest_of() {
  tar -xOf "$1" index.json | python3 "$parser"
}

# digest_of_the_bytes reads the digest of the bytes of the manifest of the
# image out of the archive itself. The digest of the index is the digest of
# the manifest of the image, and the bytes of that manifest are in the
# archive: the proof compares the two, so the digest of the index is proved
# to be the digest of the image and not the digest of something else.
digest_of_the_bytes() {
  hex=${1#sha256:}
  tar -xOf "$2" "blobs/sha256/$hex" | sha256sum | cut -d' ' -f1
}

# The build of the proof is the build of the publication: the same context,
# the same Dockerfile, the same epoch of the exporter and no cache, so that
# the two builds cannot share a layer.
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

if ! first=$(digest_of "$work/first.tar"); then
  echo "the build of the proof reported no digest of the manifest of the image" >&2
  exit 1
fi
if ! second=$(digest_of "$work/second.tar"); then
  echo "the build of the proof reported no digest of the manifest of the image" >&2
  exit 1
fi
if [ -z "$first" ] || [ -z "$second" ]; then
  echo "the build of the proof reported no digest of the manifest of the image" >&2
  exit 1
fi
if [ "$first" != "$second" ]; then
  echo "two builds of one commit produced two digests: $first and $second" >&2
  echo "the image is not a function of its source" >&2
  exit 1
fi

# The digest of the index is the digest of the bytes of the manifest of the
# image: the archive holds the manifest, and the proof reads its bytes and
# hashes them.
for archive in "$work/first.tar" "$work/second.tar"; do
  bytes="sha256:$(digest_of_the_bytes "$first" "$archive")"
  if [ "$bytes" != "$first" ]; then
    echo "the digest of the index ($first) is not the digest of the bytes of the manifest ($bytes)" >&2
    echo "the image of the proof is not the image the index names" >&2
    exit 1
  fi
done

echo "two builds of one commit produced the same digest: $first"
echo "the digest is the digest of the bytes of the manifest of the image"
echo "digest=$first" >> "$output"

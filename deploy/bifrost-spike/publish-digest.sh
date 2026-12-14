#!/usr/bin/env bash
# Name the artifact of this run by the digest of the image it pushed.
#
# The build action reports the digest of the index it pushed. The index
# carries the manifest of the image and the attestations of the build (the
# provenance and the SBOM), and the attestations carry the moment of the
# build: the digest of the index moves for a source that did not change.
# The manifest of the image does not move. It is the image itself, it is
# what two builds of one source produce, and it is what the deployment pulls
# and what the proof runs against. The identity of the artifact is therefore
# the digest of the manifest, read out of the index of this very build.
#
# The index is read by its digest and not by its tag: the tag is a name
# that the next publication moves, and a run that read the tag could prove
# the build of another run.
#
# The script writes the immutable reference of the artifact:
#
#   image=<repository>@<digest>   the reference the proof and the pin use
#   digest=<digest>               the digest of the image of this run
#
# A build that reported no usable digest is a failed run: the proof and the
# pin of an artifact nobody can name would be a proof of nothing.
set -eu

digest=${BUILD_DIGEST:-}
image=${IMAGE:-}
output=${GITHUB_OUTPUT:-/dev/stdout}
digest_file=${DIGEST_FILE:-}
docker=${DOCKER_COMMAND:-docker}

root=$(cd "$(dirname "$0")/../.." && pwd)

if ! printf '%s' "$digest" | grep -Eq '^sha256:[0-9a-f]{64}$'; then
  echo "the build of this run reported no usable digest: '$digest'" >&2
  echo "no image was proven and the deployment pin was not changed" >&2
  exit 1
fi

if [ -z "$image" ]; then
  echo "the image of this run has no name" >&2
  echo "no image was proven and the deployment pin was not changed" >&2
  exit 1
fi

# The manifest of the image out of the index of this build.
manifest=$("$docker" buildx imagetools inspect --raw "$image@$digest" \
  | python3 "$root/deploy/bifrost-spike/manifest-digest.py") || {
  echo "the index of the build of this run carries no image" >&2
  echo "no image was proven and the deployment pin was not changed" >&2
  exit 1
}

if ! printf '%s' "$manifest" | grep -Eq '^sha256:[0-9a-f]{64}$'; then
  echo "the index of the build of this run reported no usable digest of an image: '$manifest'" >&2
  echo "no image was proven and the deployment pin was not changed" >&2
  exit 1
fi

reference="$image@$manifest"
echo "image=$reference" >> "$output"
echo "digest=$manifest" >> "$output"
echo "index_image=$image@$digest" >> "$output"
echo "index_digest=$digest" >> "$output"

if [ -n "$digest_file" ]; then
  printf '%s\n' "$manifest" > "$digest_file"
fi

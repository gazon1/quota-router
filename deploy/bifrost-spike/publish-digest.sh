#!/usr/bin/env bash
# Name the artifact of this run by the digest of its own build.
#
# The build action reports the digest of the manifest it pushed. That digest
# belongs to this build: a tag does not, because a tag is a name that the
# next publication moves. A run that read the tag could prove the build of
# another run and pin it, so the digest of the build is the only source of
# the identity of the artifact here.
#
# The script writes the immutable reference of the artifact:
#
#   image=<repository>@<digest>   the reference the proof and the pin use
#   digest=<digest>               the digest of the build of this run
#
# A build that reported no usable digest is a failed run: the proof and the
# pin of an artifact nobody can name would be a proof of nothing.
set -eu

digest=${BUILD_DIGEST:-}
image=${IMAGE:-}
output=${GITHUB_OUTPUT:-/dev/stdout}
digest_file=${DIGEST_FILE:-}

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

reference="$image@$digest"
echo "image=$reference" >> "$output"
echo "digest=$digest" >> "$output"

if [ -n "$digest_file" ]; then
  printf '%s\n' "$digest" > "$digest_file"
fi

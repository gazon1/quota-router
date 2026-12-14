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

# describe says what differs between the two archives of a failed proof: the
# layers of the manifest of the image, the file of the layer that differs and
# the byte of that file where the two differ. A proof that fails has to name
# the cause, or the cause has to be looked for in the dark.
describe() {
  python3 - "$work/first.tar" "$work/second.tar" <<'PY'
import io
import json
import sys
import tarfile


def image_manifest(archive):
    """The manifest of the image of an archive, and the archive itself."""
    tf = tarfile.open(archive)
    index = json.loads(tf.extractfile("index.json").read())
    manifests = [
        m
        for m in index["manifests"]
        if m.get("mediaType") == "application/vnd.oci.image.manifest.v1+json"
        and (m.get("platform") or {}).get("architecture") == "amd64"
    ]
    if len(manifests) != 1:
        raise SystemExit("the archive does not hold exactly one image manifest")
    digest = manifests[0]["digest"].split(":")[1]
    manifest = json.loads(tf.extractfile("blobs/sha256/" + digest).read())
    return tf, manifest


def files(tf, blob):
    """The files of a layer of an archive, with their bytes."""
    inner = tarfile.open(fileobj=io.BytesIO(tf.extractfile("blobs/sha256/" + blob).read()))
    return {
        m.name: inner.extractfile(m).read()
        for m in inner.getmembers()
        if m.isfile()
    }


first_tf, first = image_manifest(sys.argv[1])
second_tf, second = image_manifest(sys.argv[2])
if first["config"]["digest"] != second["config"]["digest"]:
    print("the configuration of the image differs")
for left, right in zip(first["layers"], second["layers"]):
    if left["digest"] == right["digest"]:
        continue
    print("the layer", left["digest"], "differs from the layer", right["digest"])
    a = files(first_tf, left["digest"].split(":")[1])
    b = files(second_tf, right["digest"].split(":")[1])
    for name in sorted(set(a) | set(b)):
        x, y = a.get(name), b.get(name)
        if x == y:
            continue
        if x is None or y is None:
            print("  the file", name, "is in one of the archives only")
            continue
        offset = next(
            (i for i in range(min(len(x), len(y))) if x[i] != y[i]),
            min(len(x), len(y)),
        )
        print("  the file", name, "differs from the byte", offset, "of", len(x), "and", len(y))
        print("   first :", x[max(0, offset - 32):offset + 32])
        print("   second:", y[max(0, offset - 32):offset + 32])
PY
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
  describe >&2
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

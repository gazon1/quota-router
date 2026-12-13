#!/usr/bin/env python3
"""Read the digest of the image out of the index of a publication.

A publication pushes an index: the index carries the manifest of the image
and the attestations of the build (the provenance and the SBOM). The
attestations carry the moment of the build, so the digest of the index moves
for a source that did not change: two publications of one commit would be
two different artifacts. The manifest of the image does not move: it is the
image itself, and it is what the deployment pulls and what the proof runs
against.

The script reads an index on the standard input and writes the digest of the
manifest of the image on the standard output. An index without an image, an
index with several images and an index that cannot be read are errors: the
identity of an artifact nobody can name is not an identity.
"""
import json
import sys

# The attestation of a build is marked in the index with this reference
# type. The manifest of the image is the one without it.
ATTESTATION_TYPE = "attestation-manifest"
ATTESTATION_KEY = "vnd.docker.reference.type"


def manifest_digest(index):
    """Return the digest of the manifest of the image of an index."""
    manifests = index.get("manifests")
    if not isinstance(manifests, list) or not manifests:
        raise ValueError("the index carries no manifest")
    images = []
    for manifest in manifests:
        if not isinstance(manifest, dict):
            continue
        annotations = manifest.get("annotations") or {}
        if annotations.get(ATTESTATION_KEY) == ATTESTATION_TYPE:
            continue
        digest = manifest.get("digest")
        if not isinstance(digest, str) or not digest.startswith("sha256:"):
            continue
        images.append(manifest)
    if not images:
        raise ValueError("the index carries no manifest of an image")
    if len(images) > 1:
        # A publication of this repository builds one image for one
        # platform. Several images in one index mean that the index is not
        # the one this publication pushed.
        raise ValueError("the index carries %d images of an image" % len(images))
    return images[0]["digest"]


def main():
    try:
        index = json.load(sys.stdin)
    except ValueError as err:
        print("the index of the publication is not readable: %s" % err, file=sys.stderr)
        return 1
    try:
        digest = manifest_digest(index)
    except ValueError as err:
        print("the index of the publication carries no image: %s" % err, file=sys.stderr)
        return 1
    print(digest)
    return 0


if __name__ == "__main__":
    sys.exit(main())

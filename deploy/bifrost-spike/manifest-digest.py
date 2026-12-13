#!/usr/bin/env python3
"""Read the digest of the image out of the index of a publication.

An index carries the manifest of the image and the attestations of the build
(the provenance and the SBOM). The attestations carry the moment of the
build, so the digest of the index moves for a source that did not change:
two publications of one commit would be two different artifacts. The
manifest of the image does not move: it is the image itself, and it is what
the deployment pulls and what the proof runs against.

The script is the one parser of the index of this repository: the
publication reads the index of the registry with it, and the proof of the
reproducibility reads the index of an OCI archive with it. Both are the same
structure, so both are read the same way.

The script reads an index on the standard input and writes the digest of the
manifest of the image on the standard output. An index without an image, an
index with several images, an index that cannot be read and an index of an
unexpected shape are errors: the identity of an artifact nobody can name is
not an identity, and a guess is not a digest.
"""
import json
import re
import sys

# The attestation of a build is marked in the index with this reference
# type. The manifest of the image is the one without it.
ATTESTATION_TYPE = "attestation-manifest"
ATTESTATION_KEY = "vnd.docker.reference.type"

# The media types of a manifest of an image. An index that carries anything
# else is an index of something else.
IMAGE_MANIFEST_TYPES = (
    "application/vnd.oci.image.manifest.v1+json",
    "application/vnd.docker.distribution.manifest.v2+json",
)

# The platform this repository publishes. The image is built for one
# platform, and an index that does not name it is an index nobody can read
# the image of.
PLATFORM_OS = "linux"
PLATFORM_ARCHITECTURE = "amd64"

# A digest is the algorithm and the hash of the bytes of a manifest.
DIGEST_PATTERN = re.compile(r"^sha256:[0-9a-f]{64}$")


def is_attestation(manifest):
    """Tell whether a manifest of an index is an attestation of a build."""
    annotations = manifest.get("annotations")
    if not isinstance(annotations, dict):
        return False
    return annotations.get(ATTESTATION_KEY) == ATTESTATION_TYPE


def manifest_digest(index):
    """Return the digest of the manifest of the image of an index.

    The index has to name one image, for the platform of this repository,
    with a digest that is a digest. Every other shape is an error.
    """
    if not isinstance(index, dict):
        raise ValueError("the index is not an index")
    manifests = index.get("manifests")
    if not isinstance(manifests, list) or not manifests:
        raise ValueError("the index carries no manifest")
    images = []
    for manifest in manifests:
        if not isinstance(manifest, dict):
            raise ValueError("the index carries a manifest that is not a manifest")
        if is_attestation(manifest):
            continue
        media_type = manifest.get("mediaType")
        if media_type not in IMAGE_MANIFEST_TYPES:
            # An index of an index, an artifact of another kind: the index of
            # this publication carries none of them.
            continue
        images.append(manifest)
    if not images:
        raise ValueError("the index carries no manifest of an image")
    if len(images) > 1:
        # A publication of this repository builds one image for one
        # platform. Several images in one index mean that the index is not
        # the one this publication pushed.
        raise ValueError("the index carries %d images of an image" % len(images))
    image = images[0]
    digest = image.get("digest")
    if not isinstance(digest, str) or not DIGEST_PATTERN.match(digest):
        raise ValueError("the index carries no usable digest of an image: %r" % (digest,))
    platform = image.get("platform")
    if not isinstance(platform, dict):
        raise ValueError("the index does not name the platform of the image")
    if platform.get("os") != PLATFORM_OS or platform.get("architecture") != PLATFORM_ARCHITECTURE:
        raise ValueError("the image of the index is not for %s/%s" % (PLATFORM_OS, PLATFORM_ARCHITECTURE))
    return digest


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

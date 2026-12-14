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

The parser is closed: it reads the shapes it knows and refuses every other
one. An index that carries a manifest of an unknown media type, an index of
an index or an attestation of another manifest is an error, even when the
index carries one manifest of an image next to it. A parser that skips what
it does not understand picks the first manifest it recognises, and the first
manifest of an index is not necessarily the manifest of the image.

The parser knows the format of Buildx that this repository publishes: an
index of the version 2 of the specification, with the manifest of the image
of the platform of the repository and the attestations of the build as
manifests of their own. Every other shape is refused: the parser is not an
OCI library, and an artifact nobody can name is not an artifact.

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
# type. The manifest of the image is the one without it, and a descriptor
# that carries the annotation with another value is an artifact this
# repository does not publish.
ATTESTATION_TYPE = "attestation-manifest"
ATTESTATION_KEY = "vnd.docker.reference.type"
# The attestation names the manifest of the image it belongs to. The
# attestation of another artifact is not an attestation of this image.
ATTESTATION_DIGEST_KEY = "vnd.docker.reference.digest"

# The media types of a manifest of an image. An index that carries anything
# else carries something this repository does not publish.
IMAGE_MANIFEST_TYPES = (
    "application/vnd.oci.image.manifest.v1+json",
    "application/vnd.docker.distribution.manifest.v2+json",
)

# The media types of an index. An index of the version 2 of the
# specification carries one of them, and a document that names another one
# is not an index this repository published.
INDEX_MEDIA_TYPES = (
    "application/vnd.oci.image.index.v1+json",
    "application/vnd.docker.distribution.manifest.list.v2+json",
)

# The version of the specification of the index.
INDEX_SCHEMA_VERSION = 2

# The platform this repository publishes. The image is built for one
# platform, and an index that does not name it is an index nobody can read
# the image of.
PLATFORM_OS = "linux"
PLATFORM_ARCHITECTURE = "amd64"

# A digest is the algorithm and the hash of the bytes of a manifest.
DIGEST_PATTERN = re.compile(r"^sha256:[0-9a-f]{64}$")


def is_digest(value):
    """Tell whether a value is a digest of a manifest."""
    return isinstance(value, str) and bool(DIGEST_PATTERN.match(value))


def reference_type(descriptor):
    """The kind of artifact a descriptor of an index names.

    A descriptor without the annotation of the reference is the manifest of
    an image. A descriptor with it is an artifact of the build, and this
    parser knows one kind of it: the attestation of the build.
    """
    annotations = descriptor.get("annotations")
    if not isinstance(annotations, dict):
        return ""
    value = annotations.get(ATTESTATION_KEY)
    if value is None:
        return ""
    if not isinstance(value, str):
        raise ValueError("the index carries a manifest with an annotation that is not a name: %r" % (value,))
    return value


def check_attestation(descriptor):
    """Check that a descriptor is a well formed attestation of a build."""
    if not is_digest(descriptor.get("digest")):
        raise ValueError("the index carries an attestation without a usable digest: %r"
                         % (descriptor.get("digest"),))
    annotations = descriptor.get("annotations")
    reference = annotations.get(ATTESTATION_DIGEST_KEY) if isinstance(annotations, dict) else None
    if not is_digest(reference):
        raise ValueError("the index carries an attestation without the digest of the image it belongs to")
    return reference


def check_descriptor(descriptor):
    """Check the shape of a descriptor of an index.

    A descriptor names the bytes of a manifest: its media type, its digest
    and its size. A descriptor that does not carry them is not a
    descriptor, and a size that is not a size cannot be compared with
    anything.
    """
    if not isinstance(descriptor, dict):
        raise ValueError("the index carries a manifest that is not a manifest")
    media_type = descriptor.get("mediaType")
    if not isinstance(media_type, str) or not media_type:
        raise ValueError("the index carries a manifest without a media type")
    if not is_digest(descriptor.get("digest")):
        raise ValueError("the index carries a manifest without a usable digest: %r"
                         % (descriptor.get("digest"),))
    size = descriptor.get("size")
    if isinstance(size, bool) or not isinstance(size, int) or size < 0:
        raise ValueError("the index carries a manifest without a usable size: %r" % (size,))
    annotations = descriptor.get("annotations")
    if annotations is not None and not isinstance(annotations, dict):
        raise ValueError("the index carries a manifest with annotations that are not annotations")


def check_index(index):
    """Check that the document is the index of a publication."""
    if not isinstance(index, dict):
        raise ValueError("the index is not an index")
    version = index.get("schemaVersion")
    if isinstance(version, bool) or not isinstance(version, int):
        raise ValueError("the index has no version of the specification")
    if version != INDEX_SCHEMA_VERSION:
        raise ValueError("the index is of the version %d of the specification and not of the version %d"
                         % (version, INDEX_SCHEMA_VERSION))
    media_type = index.get("mediaType")
    if media_type is not None and media_type not in INDEX_MEDIA_TYPES:
        raise ValueError("the index is of an unexpected media type: %r" % (media_type,))
    manifests = index.get("manifests")
    if not isinstance(manifests, list) or not manifests:
        raise ValueError("the index carries no manifest")


def manifest_digest(index):
    """Return the digest of the manifest of the image of an index.

    The index has to name one image, for the platform of this repository,
    with a digest that is a digest, and nothing else this parser does not
    know. Every other shape is an error.
    """
    if not isinstance(index, dict):
        raise ValueError("the index is not an index")
    check_index(index)
    manifests = index["manifests"]
    images = []
    attestations = []
    for descriptor in manifests:
        check_descriptor(descriptor)
        media_type = descriptor.get("mediaType")
        if media_type not in IMAGE_MANIFEST_TYPES:
            # An index of an index, an artifact of another kind: the index of
            # this publication carries none of them, and a descriptor this
            # parser does not understand is an error and not a descriptor to
            # skip.
            raise ValueError("the index carries a manifest of an unexpected media type: %r" % media_type)
        kind = reference_type(descriptor)
        if kind and kind != ATTESTATION_TYPE:
            # The descriptor names an artifact this parser does not know: an
            # attestation of another kind is not the image, and it is not
            # something to skip.
            raise ValueError("the index carries a manifest of an unexpected kind: %r" % kind)
        if kind == ATTESTATION_TYPE:
            attestations.append((descriptor, check_attestation(descriptor)))
            continue
        images.append(descriptor)
    if not images:
        raise ValueError("the index carries no manifest of an image")
    if len(images) > 1:
        # A publication of this repository builds one image for one
        # platform. Several images in one index mean that the index is not
        # the one this publication pushed.
        raise ValueError("the index carries %d images of an image" % len(images))
    image = images[0]
    digest = image.get("digest")
    if not is_digest(digest):
        raise ValueError("the index carries no usable digest of an image: %r" % (digest,))
    platform = image.get("platform")
    if not isinstance(platform, dict):
        raise ValueError("the index does not name the platform of the image")
    if platform.get("os") != PLATFORM_OS or platform.get("architecture") != PLATFORM_ARCHITECTURE:
        raise ValueError("the image of the index is not for %s/%s" % (PLATFORM_OS, PLATFORM_ARCHITECTURE))
    for descriptor, reference in attestations:
        # The attestation belongs to the manifest of the image. An
        # attestation of another manifest is an unexpected shape, and the
        # identity of the image is not proven by it.
        if reference != digest:
            raise ValueError("the index carries an attestation of the manifest %s and not of the image %s"
                             % (reference, digest))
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

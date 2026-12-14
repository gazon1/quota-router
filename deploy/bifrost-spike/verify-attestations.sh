#!/usr/bin/env bash
# Verify the registry-side provenance and SBOM attached by BuildKit.
#
# BuildKit publishes both attestations in one OCI attestation manifest that
# names the image manifest as its subject. The digest the deployment pins is
# that image manifest. This script reads the index of the run, finds the
# attestation bound to the pinned digest, and requires exactly one SLSA
# provenance predicate and one SPDX SBOM predicate.
set -eu

index_image=${INDEX_IMAGE:-}
image_reference=${IMAGE_REFERENCE:-}
report=${REPORT:-attestation-report.txt}
docker=${DOCKER_COMMAND:-docker}

if ! printf '%s' "$index_image" | grep -Eq '@sha256:[0-9a-f]{64}$'; then
  echo "the index of the publication has no digest: '$index_image'" >&2
  exit 1
fi
if ! printf '%s' "$image_reference" | grep -Eq '@sha256:[0-9a-f]{64}$'; then
  echo "the published image has no digest: '$image_reference'" >&2
  exit 1
fi

repository=${image_reference%@*}
image_digest=${image_reference##*@}
index=$("$docker" buildx imagetools inspect --raw "$index_image")

# The index must carry one image, and its digest must be the digest of the
# artifact this run proved and will pin.
published=$(printf '%s' "$index" | python3 "$(dirname "$0")/manifest-digest.py")
test "$published" = "$image_digest"

attestation_digest=$(printf '%s' "$index" | jq -er --arg image "$image_digest" '
  [.manifests[] | select(
    .annotations["vnd.docker.reference.type"] == "attestation-manifest" and
    .annotations["vnd.docker.reference.digest"] == $image
  )] | if length == 1 then .[0].digest else error("expected one attestation for the image") end
')

attestation=$("$docker" buildx imagetools inspect --raw "$repository@$attestation_digest")
subject=$(printf '%s' "$attestation" | jq -er '.subject.digest')
test "$subject" = "$image_digest"

predicate_digest() {
  printf '%s' "$attestation" | jq -er --arg type "$1" '
    [.layers[] | select(.annotations["in-toto.io/predicate-type"] == $type)] |
    if length == 1 then .[0].digest else error("expected one predicate of " + $type) end
  '
}

provenance_digest=$(predicate_digest https://slsa.dev/provenance/v1)
sbom_digest=$(predicate_digest https://spdx.dev/Document)

{
  echo "published_image_digest=${image_digest}"
  echo "attestation_index_digest=${index_image##*@}"
  echo "attestation_manifest_digest=${attestation_digest}"
  echo "attestation_subject_digest=${subject}"
  echo "provenance_predicate_digest=${provenance_digest}"
  echo "sbom_predicate_digest=${sbom_digest}"
} > "$report"
cat "$report"

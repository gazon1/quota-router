#!/usr/bin/env bash
# Decide whether the artifact of this run can differ from the published one.
#
# The gate of the publication answers whether this run may publish: only a
# merge into main publishes. This script answers the second question: can
# the artifact of this run differ from the published one? A merge that
# changes none of the inputs of the image publishes nothing, so the
# published digest and its proof stay as they are and the deployment pin
# does not move for a change that cannot change the artifact.
#
# The inputs of the image are the files that the list
# deploy/bifrost-spike/image-inputs.txt names. The list is a file of the
# repository and not a constant of this script, so a test can read it and
# prove that it holds every input of the build. The list names:
#
#   the files that change the bytes of the image: the pinned upstream
#   commit, the checkout of that source, the build itself and the hook
#   sources of this repository;
#
#   the files that change the proof of the image: the configuration the
#   gateway runs, because the proof of the published digest was made with
#   it;
#
#   the files that change the parameters of the build: the workflow, because
#   it names the context, the arguments, the platforms and the settings of
#   BuildKit, and a change of it can change the bytes of the artifact even
#   when no file of the build changes.
#
# A change of the list itself is a change of the image inputs, and the list
# is a part of the sources of the publication: it is the decision of the
# repository of what the inputs are.
#
# Everything else is not an input of the image: the documentation of this
# repository, its tests and the files of the repository that the build never
# reads. A change of those files cannot change the artifact, so it publishes
# nothing.
#
# The published artifact is the build of the commit that the pin records:
# deploy/bifrost-image.env names it. The inputs of that commit and the
# inputs of the current commit are compared, so a change that cancels
# another change is seen for what it is: no change of the artifact.
#
# The script writes the answer to the output of the step:
#
#   publish=true   the artifact can change, the run may publish
#   publish=false  the artifact cannot change, the run publishes nothing
#
# Every unknown is a publication: an unknown published commit, a failed
# comparison and a missing list all publish. Only a proven identity of the
# inputs publishes nothing.
set -eu

output=${GITHUB_OUTPUT:-/dev/stdout}
pin=deploy/bifrost-image.env
list=deploy/bifrost-spike/image-inputs.txt

# The script is run from the root of the repository: it reads the pin and
# the inputs of the image of the repository.
root=$(cd "$(dirname "$0")/../.." && pwd)
cd "$root"

# The list of the inputs is read from the repository: a path on a line is
# an input, the empty lines and the lines that start with a # are not.
sources=()
if [ -f "$list" ]; then
  while IFS= read -r line || [ -n "$line" ]; do
    case "$line" in
      ""|\#*) continue ;;
    esac
    sources+=("$line")
  done < "$list"
fi

publish=true
if [ "${#sources[@]}" -eq 0 ]; then
  echo "the list of the inputs of the image is missing or empty: the artifact of the run may differ from the published one"
else
  # The list itself is compared: a change of the list changes the question
  # the publication asks, so it publishes rather than to answer it for the
  # published artifact.
  sources+=("$list")
  # The pin names the commit of the source of the published artifact. A pin
  # that is not there names no commit, and a commit that cannot be read names
  # no commit either: both mean that the artifact of the run may differ from
  # the published one, and both publish.
  if [ -f "$pin" ]; then
    published=$(sed -n 's/^BIFROST_SOURCE_COMMIT=//p' "$pin" | tr -d '[:space:]')
  else
    published=""
  fi

  if [ -z "$published" ]; then
    echo "$pin names no source commit: the artifact of the run may differ from the published one"
  elif ! git cat-file -e "$published^{commit}" 2>/dev/null; then
    echo "the source commit $published of the published artifact is unknown here: the artifact may differ from it"
  elif ! git rev-parse --verify --quiet HEAD >/dev/null; then
    echo "the checkout of this run has no commit of its own: the artifact may differ from the published one"
  else
    # The comparison of the trees of Git decides: the inputs of the image
    # are the ones of the published artifact, byte for byte, so the build
    # of this run is the build of the published one.
    #
    # A failure of the comparison is not a proof of an identity: git diff
    # answers 1 for a difference and more than 1 for a failure, and only
    # the first of them is a proof that the artifact changed.
    set +e
    git diff --quiet "$published" HEAD -- "${sources[@]}"
    difference=$?
    set -e
    case "$difference" in
      0)
        publish=false
        echo "the inputs of the image are the ones of the published artifact ($published)"
        ;;
      1)
        echo "the inputs of the image differ from the ones of the published artifact ($published)"
        ;;
      *)
        echo "the comparison of the inputs of the image failed (git diff answered $difference): the artifact may differ from the published one"
        ;;
    esac
  fi
fi

echo "publish=$publish" >> "$output"

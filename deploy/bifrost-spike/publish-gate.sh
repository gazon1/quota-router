#!/usr/bin/env bash
# Decide whether this run may publish the image of the gateway.
#
# The publication is the gate of a merge: only a merge into main publishes
# the image and writes the deployment pin. A manual run publishes only when
# the operator asks for it explicitly, and only on main. A manual run that
# asks for a publication of any other ref is refused with an error: the
# operator has to know that nothing was published.
#
# The decision is one decision, made here, and the jobs of the workflow
# follow the answer of this script. The script writes the answer to the
# output of the step:
#
#   publish=true   the run may publish
#   publish=false  the run may not publish
set -eu

event=${GITHUB_EVENT_NAME:-}
ref=${GITHUB_REF:-}
requested=${PUBLISH_INPUT:-false}
main_ref=refs/heads/main
# The answer goes to the output of the step of the workflow, and to the
# standard output when the script is run by hand.
output=${GITHUB_OUTPUT:-/dev/stdout}

# A manual run that asks for the publication of a branch that was never
# merged is a mistake of the operator, and the run says so instead of
# ending quietly.
if [ "$event" = "workflow_dispatch" ] && [ "$requested" = "true" ] && [ "$ref" != "$main_ref" ]; then
  echo "the publication is the gate of a merge into $main_ref, and the ref of this run is '$ref'" >&2
  echo "no image was published and the deployment pin was not changed" >&2
  exit 1
fi

publish=false
if [ "$ref" = "$main_ref" ]; then
  if [ "$event" = "push" ]; then
    publish=true
  elif [ "$event" = "workflow_dispatch" ] && [ "$requested" = "true" ]; then
    publish=true
  fi
fi

echo "publish=$publish" >> "$output"

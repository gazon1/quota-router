"""The proofs of the image have to be able to take their run back.

The gateway writes its spool into the directory of the run, and the
directory of the run belongs to the user of the proof. A container that
writes as another user leaves a directory the proof cannot read and cannot
remove: the proof of a runner whose user is not the user of the image fails
on the permissions of the host and not on the gateway.

The proofs therefore start the gateway as the user of the proof. The tests
of this module hold that property of the two proofs that run the image.
"""
import os
from pathlib import Path

import pytest

REPO = Path(__file__).resolve().parents[3]

PROOFS = (
    REPO / "deploy" / "bifrost-spike" / "e2e-published.py",
    REPO / "deploy" / "bifrost-bench" / "cancel_proof.py",
)


@pytest.mark.parametrize("proof", PROOFS, ids=lambda path: path.name)
def test_the_gateway_of_the_proof_writes_as_the_user_of_the_proof(proof):
    """The container of the gateway writes as the user of the proof."""
    source = proof.read_text(encoding="utf-8")
    assert '"--user", "%d:%d" % (os.getuid(), os.getgid())' in source, (
        "%s does not start the gateway as the user of the proof: the run of "
        "the proof leaves a directory the proof cannot read and cannot "
        "remove" % proof)


@pytest.mark.parametrize("proof", PROOFS, ids=lambda path: path.name)
def test_the_proof_removes_the_directory_of_the_run(proof):
    """The proof takes the directory of the run back when it is done."""
    source = proof.read_text(encoding="utf-8")
    assert "shutil.rmtree(self.work" in source, (
        "%s does not remove the directory of the run: the run of the proof "
        "leaves its files behind" % proof)

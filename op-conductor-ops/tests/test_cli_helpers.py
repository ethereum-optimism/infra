from unittest.mock import patch, MagicMock

import pytest
import requests
import typer

from op_conductor_ops.cli import (
    _pause_or_resume_one,
    _refuse_if_mixed_cluster,
    _unpaused_members,
)
from op_conductor_ops.network import Network
from op_conductor_ops.sequencer import Sequencer


def make_sequencer(sequencer_id, conductor_active=None, managed=True):
    sequencer = Sequencer(
        sequencer_id=sequencer_id,
        raft_addr=f"{sequencer_id}:50050",
        conductor_rpc_url=f"http://{sequencer_id}/conductor",
        node_rpc_url=f"http://{sequencer_id}/node",
        voting=True,
        managed=managed,
    )
    sequencer.conductor_active = conductor_active
    return sequencer


def test_unpaused_members_lists_active_and_unknown():
    paused = make_sequencer("paused-0", conductor_active=False)
    active = make_sequencer("active-0", conductor_active=True)
    unknown = make_sequencer("unknown-0", conductor_active=None)

    offenders = _unpaused_members([paused, active, unknown])

    assert "paused-0" not in " ".join(offenders)
    assert any("active-0" in o and "active" in o for o in offenders)
    assert any("unknown-0" in o and "poll failed" in o for o in offenders)


def test_refuse_if_mixed_cluster_passes_for_homogeneous_network():
    network = Network("net", [make_sequencer("m0")])
    # Should not raise.
    _refuse_if_mixed_cluster(network, "net")


def test_refuse_if_mixed_cluster_refuses_for_mixed_network():
    network = Network(
        "net", [make_sequencer("m0"), make_sequencer("u0", managed=False)]
    )
    with pytest.raises(typer.Exit):
        _refuse_if_mixed_cluster(network, "net")


def test_pause_or_resume_one_reports_success():
    sequencer = make_sequencer("seq-0")
    resp = MagicMock()
    resp.raise_for_status.return_value = None
    resp.json.return_value = {"result": None}
    with patch("op_conductor_ops.cli.requests.post", return_value=resp):
        ok, err = _pause_or_resume_one(sequencer, "pause")
    assert ok is True
    assert err is None


def test_pause_or_resume_one_reports_timeout_as_outcome_unknown():
    sequencer = make_sequencer("seq-0")
    with patch(
        "op_conductor_ops.cli.requests.post",
        side_effect=requests.exceptions.Timeout("boom"),
    ):
        ok, err = _pause_or_resume_one(sequencer, "pause")
    assert ok is False
    assert "outcome unknown" in err
    assert "idempotent" in err


def test_pause_or_resume_one_reports_rpc_error():
    sequencer = make_sequencer("seq-0")
    resp = MagicMock()
    resp.raise_for_status.return_value = None
    resp.json.return_value = {"error": "conductor is already paused"}
    with patch("op_conductor_ops.cli.requests.post", return_value=resp):
        ok, err = _pause_or_resume_one(sequencer, "pause")
    assert ok is False
    assert "already paused" in err

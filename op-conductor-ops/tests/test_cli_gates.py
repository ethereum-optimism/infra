"""End-to-end tests for the mixed-cluster safety gates, exercised through the
actual CLI commands (not just the helper functions) so the flag wiring itself
is covered: --force vs --accept-unmanaged-risk independence, the raft-leader
requirement for force-active-sequencer, and the live-suffrage check for
transfer-leader --accept-unmanaged-risk. Tests also assert on which RPCs were
actually sent, since "never writes to the wrong place" is the core invariant
of the whole feature."""

from unittest.mock import MagicMock, patch

import pytest
import requests
from typer.testing import CliRunner

from op_conductor_ops.cli import app

runner = CliRunner()

MIXED_CONFIG = """
[networks.net]
sequencers = ["seq-m0", "seq-m1", "seq-u0"]

[sequencers.seq-m0]
raft_addr = "seq-m0:50050"
conductor_rpc_url = "http://seq-m0/conductor"
node_rpc_url = "http://seq-m0/node"
voting = true

[sequencers.seq-m1]
raft_addr = "seq-m1:50050"
conductor_rpc_url = "http://seq-m1/conductor"
node_rpc_url = "http://seq-m1/node"
voting = true

[sequencers.seq-u0]
raft_addr = "seq-u0:50050"
voting = true
managed = false
"""


@pytest.fixture
def mixed_config(tmp_path):
    path = tmp_path / "config.toml"
    path.write_text(MIXED_CONFIG)
    return str(path)


def _resp(result=None, error=None):
    resp = MagicMock()
    resp.raise_for_status.return_value = None
    resp.json.return_value = {"error": error} if error else {"result": result}
    return resp


def _seq_id(url):
    # "http://seq-m0/conductor" -> "seq-m0"
    return url.split("//")[1].split("/")[0]


class RpcRecorder:
    """A single fake `requests.post` that answers polling and write RPCs for
    both seq-m0/seq-m1's managed URLs, and records every call so tests can
    assert on what was actually sent - in particular, that nothing is ever
    posted to an unmanaged member's (empty, since seq-u0 sets no URLs) URL.

    cli.py and sequencer.py both `import requests`, so they share the same
    module object - there is exactly one `requests.post` to patch, and it
    has to handle both the polling RPCs (sequencer.py) and any write RPCs a
    test's command goes on to issue (cli.py)."""

    def __init__(
        self,
        conductor_leader_by_id=None,
        conductor_active_by_id=None,
        cluster_membership=None,
        cluster_membership_error=None,
    ):
        self.calls = []  # list of (url, method, params)
        self.conductor_leader_by_id = conductor_leader_by_id or {}
        self.conductor_active_by_id = conductor_active_by_id or {}
        self.cluster_membership = cluster_membership
        self.cluster_membership_error = cluster_membership_error

    def __call__(self, url, json=None, timeout=None):
        method = json["method"]
        self.calls.append((url, method, json.get("params")))

        if method == "conductor_active":
            return _resp(self.conductor_active_by_id.get(_seq_id(url), False))
        if method == "conductor_leader":
            return _resp(self.conductor_leader_by_id.get(_seq_id(url), False))
        if method == "conductor_sequencerHealthy":
            return _resp(True)
        if method == "admin_sequencerActive":
            return _resp(False)
        if method == "optimism_syncStatus":
            return _resp({"unsafe_l2": {"number": 1, "hash": "0xabc"}})
        if method == "conductor_clusterMembership":
            if self.cluster_membership_error is not None:
                raise self.cluster_membership_error
            return _resp({"servers": self.cluster_membership or []})
        if method in ("admin_stopSequencer", "admin_startSequencer"):
            return _resp("0xabc")
        return _resp(None)

    def write_calls(self):
        poll_methods = {
            "conductor_active",
            "conductor_leader",
            "conductor_sequencerHealthy",
            "admin_sequencerActive",
            "optimism_syncStatus",
        }
        return [c for c in self.calls if c[1] not in poll_methods]

    def posted_to_unmanaged(self):
        # seq-u0 has no conductor_rpc_url/node_rpc_url, so config.py leaves
        # them as "" - any call with an empty URL would have targeted it.
        return [c for c in self.calls if c[0] == ""]


def invoke(config, *args):
    return runner.invoke(app, ["--config", config, *args])


# --- force-active-sequencer ---------------------------------------------


def test_force_active_sequencer_refuses_on_mixed_cluster_without_flag(mixed_config):
    recorder = RpcRecorder()
    with patch("op_conductor_ops.sequencer.requests.post", side_effect=recorder):
        result = invoke(mixed_config, "force-active-sequencer", "net", "seq-m0")
    assert result.exit_code == 1
    assert "--accept-unmanaged-risk" in result.output
    assert recorder.write_calls() == []


def test_force_flag_alone_does_not_bypass_mixed_cluster_gate(mixed_config):
    """--force must not substitute for --accept-unmanaged-risk (N1)."""
    recorder = RpcRecorder()
    with patch("op_conductor_ops.sequencer.requests.post", side_effect=recorder):
        result = invoke(
            mixed_config, "force-active-sequencer", "net", "seq-m0", "--force"
        )
    assert result.exit_code == 1
    assert "--accept-unmanaged-risk" in result.output
    assert recorder.write_calls() == []


def test_force_active_sequencer_refuses_non_leader_target_even_with_flag(
    mixed_config,
):
    recorder = RpcRecorder()
    with patch("op_conductor_ops.sequencer.requests.post", side_effect=recorder):
        result = invoke(
            mixed_config,
            "force-active-sequencer",
            "net",
            "seq-m0",
            "--accept-unmanaged-risk",
        )
    assert result.exit_code == 1
    assert "not currently the raft leader" in result.output
    assert recorder.write_calls() == []


def test_force_active_sequencer_message_distinguishes_poll_failure_from_false(
    mixed_config,
):
    """seq-m0's conductor_leader poll fails outright (not just False)."""
    with patch(
        "op_conductor_ops.sequencer.requests.post",
        side_effect=requests.exceptions.ConnectionError("unreachable"),
    ):
        result = invoke(
            mixed_config,
            "force-active-sequencer",
            "net",
            "seq-m0",
            "--accept-unmanaged-risk",
        )
    assert result.exit_code == 1
    # Console line-wrapping can split the phrase across lines; check the
    # pieces rather than the exact substring.
    assert "unknown" in result.output
    assert "poll failed" in result.output


def test_force_active_sequencer_succeeds_for_leader_with_flag(mixed_config):
    recorder = RpcRecorder(conductor_leader_by_id={"seq-m0": True})
    with patch("op_conductor_ops.sequencer.requests.post", side_effect=recorder):
        result = invoke(
            mixed_config,
            "force-active-sequencer",
            "net",
            "seq-m0",
            "--accept-unmanaged-risk",
        )
    assert result.exit_code == 0, result.output
    assert "Successfully forced" in result.output
    # admin_startSequencer must have gone to seq-m0's node URL specifically.
    starts = [c for c in recorder.calls if c[1] == "admin_startSequencer"]
    assert len(starts) == 1
    assert starts[0][0] == "http://seq-m0/node"
    assert recorder.posted_to_unmanaged() == []


# --- halt-sequencer -------------------------------------------------------


def test_halt_sequencer_refuses_on_mixed_cluster_without_flag(mixed_config):
    recorder = RpcRecorder()
    with patch("op_conductor_ops.sequencer.requests.post", side_effect=recorder):
        result = invoke(mixed_config, "halt-sequencer", "net")
    assert result.exit_code == 1
    assert "--accept-unmanaged-risk" in result.output
    assert recorder.write_calls() == []


def test_halt_sequencer_force_alone_does_not_bypass_mixed_cluster_gate(mixed_config):
    recorder = RpcRecorder()
    with patch("op_conductor_ops.sequencer.requests.post", side_effect=recorder):
        result = invoke(mixed_config, "halt-sequencer", "net", "--force")
    assert result.exit_code == 1
    assert "--accept-unmanaged-risk" in result.output
    assert recorder.write_calls() == []


def test_halt_sequencer_lists_unpaused_managed_member(mixed_config):
    """With --accept-unmanaged-risk, a managed conductor reported active
    (not paused) must still block the halt and be named in the error."""
    recorder = RpcRecorder(conductor_active_by_id={"seq-m0": True})
    with patch("op_conductor_ops.sequencer.requests.post", side_effect=recorder):
        result = invoke(
            mixed_config, "halt-sequencer", "net", "--accept-unmanaged-risk"
        )
    assert result.exit_code == 1
    assert "seq-m0" in result.output
    assert "active" in result.output
    assert recorder.write_calls() == []


# --- transfer-leader (R7: unmanaged target, live suffrage) ----------------

VOTER = {"id": "seq-u0", "suffrage": 0}
NONVOTER = {"id": "seq-u0", "suffrage": 1}


def test_transfer_leader_refuses_unmanaged_target_without_flag(mixed_config):
    recorder = RpcRecorder()
    with patch("op_conductor_ops.sequencer.requests.post", side_effect=recorder):
        result = invoke(mixed_config, "transfer-leader", "net", "seq-u0")
    assert result.exit_code == 1
    assert "--accept-unmanaged-risk" in result.output
    assert recorder.write_calls() == []


def test_transfer_leader_to_unmanaged_voter_sends_to_managed_leader(mixed_config):
    recorder = RpcRecorder(
        conductor_leader_by_id={"seq-m0": True},
        conductor_active_by_id={"seq-m0": True},  # leader must not be paused
        cluster_membership=[VOTER],
    )
    with patch("op_conductor_ops.sequencer.requests.post", side_effect=recorder):
        result = invoke(
            mixed_config,
            "transfer-leader",
            "net",
            "seq-u0",
            "--accept-unmanaged-risk",
        )
    assert result.exit_code == 0, result.output
    transfers = [
        c for c in recorder.calls if c[1] == "conductor_transferLeaderToServer"
    ]
    assert len(transfers) == 1
    url, _, params = transfers[0]
    # Sent to the managed leader's conductor RPC, targeting seq-u0.
    assert url == "http://seq-m0/conductor"
    assert params == ["seq-u0", "seq-u0:50050"]


def test_transfer_leader_refuses_unmanaged_nonvoter(mixed_config):
    recorder = RpcRecorder(
        conductor_leader_by_id={"seq-m0": True},
        conductor_active_by_id={"seq-m0": True},
        cluster_membership=[NONVOTER],
    )
    with patch("op_conductor_ops.sequencer.requests.post", side_effect=recorder):
        result = invoke(
            mixed_config,
            "transfer-leader",
            "net",
            "seq-u0",
            "--accept-unmanaged-risk",
        )
    assert result.exit_code == 1
    assert "not a voter in the live raft membership" in result.output
    assert recorder.write_calls() == [
        c for c in recorder.calls if c[1] == "conductor_clusterMembership"
    ]


def test_transfer_leader_refuses_target_missing_from_membership(mixed_config):
    recorder = RpcRecorder(
        conductor_leader_by_id={"seq-m0": True},
        conductor_active_by_id={"seq-m0": True},
        cluster_membership=[],  # seq-u0 hasn't joined the raft cluster
    )
    with patch("op_conductor_ops.sequencer.requests.post", side_effect=recorder):
        result = invoke(
            mixed_config,
            "transfer-leader",
            "net",
            "seq-u0",
            "--accept-unmanaged-risk",
        )
    assert result.exit_code == 1
    assert "not in the current raft membership" in result.output


def test_transfer_leader_refuses_when_membership_read_fails(mixed_config):
    recorder = RpcRecorder(
        conductor_leader_by_id={"seq-m0": True},
        conductor_active_by_id={"seq-m0": True},
        cluster_membership_error=requests.exceptions.ConnectionError("down"),
    )
    with patch("op_conductor_ops.sequencer.requests.post", side_effect=recorder):
        result = invoke(
            mixed_config,
            "transfer-leader",
            "net",
            "seq-u0",
            "--accept-unmanaged-risk",
        )
    assert result.exit_code == 1
    assert "Could not read live cluster membership" in result.output
    transfers = [
        c for c in recorder.calls if c[1] == "conductor_transferLeaderToServer"
    ]
    assert transfers == []


# --- other writes refuse against an unmanaged member ----------------------


def test_override_leader_refuses_unmanaged_target(mixed_config):
    recorder = RpcRecorder()
    with patch("op_conductor_ops.sequencer.requests.post", side_effect=recorder):
        result = invoke(mixed_config, "override-leader", "net", "seq-u0", "--y")
    assert result.exit_code == 1
    assert "not managed" in result.output
    assert recorder.write_calls() == []


def test_set_rollup_boost_mode_refuses_unmanaged_target(mixed_config):
    recorder = RpcRecorder()
    with patch("op_conductor_ops.sequencer.requests.post", side_effect=recorder):
        result = invoke(
            mixed_config, "set-rollup-boost-mode", "net", "seq-u0", "enabled"
        )
    assert result.exit_code == 1
    assert "not managed" in result.output
    assert recorder.write_calls() == []


def test_pause_refuses_explicit_unmanaged_target(mixed_config):
    recorder = RpcRecorder()
    with patch("op_conductor_ops.sequencer.requests.post", side_effect=recorder):
        # sequencer_id has a default, so typer exposes it as --sequencer-id,
        # not a positional argument.
        result = invoke(mixed_config, "pause", "net", "--sequencer-id", "seq-u0")
    assert result.exit_code == 1
    assert "not managed" in result.output
    assert recorder.write_calls() == []


def test_remove_server_unknown_raft_member_needs_force_on_mixed_cluster(
    mixed_config,
):
    def make_recorder():
        return RpcRecorder(
            conductor_leader_by_id={"seq-m0": True},
            cluster_membership=[{"id": "ghost", "suffrage": 0}],
        )

    without_force = make_recorder()
    with patch("op_conductor_ops.sequencer.requests.post", side_effect=without_force):
        refused = invoke(mixed_config, "remove-server", "net", "ghost")
    assert refused.exit_code == 1
    assert "--force" in refused.output
    assert [c for c in without_force.calls if c[1] == "conductor_removeServer"] == []

    with_force = make_recorder()
    with patch("op_conductor_ops.sequencer.requests.post", side_effect=with_force):
        forced = invoke(mixed_config, "remove-server", "net", "ghost", "--force")
    assert forced.exit_code == 0, forced.output
    removes = [c for c in with_force.calls if c[1] == "conductor_removeServer"]
    assert len(removes) == 1

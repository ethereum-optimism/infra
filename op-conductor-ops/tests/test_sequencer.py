from unittest.mock import patch, MagicMock

import requests

from op_conductor_ops.sequencer import Sequencer


def make_sequencer(**overrides):
    kwargs = dict(
        sequencer_id="seq-0",
        raft_addr="seq-0:50050",
        conductor_rpc_url="http://seq-0/conductor",
        node_rpc_url="http://seq-0/node",
        voting=True,
        managed=True,
    )
    kwargs.update(overrides)
    return Sequencer(**kwargs)


def _resp(result):
    resp = MagicMock()
    resp.raise_for_status.return_value = None
    resp.json.return_value = {"result": result}
    return resp


RESULTS = {
    "conductor_active": False,
    "conductor_leader": True,
    "conductor_sequencerHealthy": True,
    "admin_sequencerActive": True,
    "optimism_syncStatus": {"unsafe_l2": {"number": 42, "hash": "0xabc"}},
}


def fake_post_factory(extra_results=None, failing_methods=None):
    results = {**RESULTS, **(extra_results or {})}
    failing_methods = failing_methods or set()

    def _post(url, json=None, timeout=None):
        method = json["method"]
        if method in failing_methods:
            raise requests.exceptions.ConnectionError(f"{method} unreachable")
        return _resp(results[method])

    return _post


def test_unmanaged_sequencer_is_never_polled():
    sequencer = make_sequencer(managed=False)
    with patch("op_conductor_ops.sequencer.requests.post") as post:
        sequencer.update()
    post.assert_not_called()
    assert sequencer.update_successful is True
    assert sequencer.conductor_active is None


def test_successful_core_poll_marks_update_successful():
    sequencer = make_sequencer()
    with patch(
        "op_conductor_ops.sequencer.requests.post",
        side_effect=fake_post_factory(),
    ):
        sequencer.update()
    assert sequencer.update_successful is True
    assert sequencer.conductor_active is False
    assert sequencer.conductor_leader is True
    assert sequencer.unsafe_l2_number == 42


def test_core_poll_failure_marks_update_unsuccessful():
    sequencer = make_sequencer()
    with patch(
        "op_conductor_ops.sequencer.requests.post",
        side_effect=fake_post_factory(failing_methods={"conductor_active"}),
    ):
        sequencer.update()
    assert sequencer.update_successful is False
    # The failed poll must leave the field unset, not stale.
    assert sequencer.conductor_active is None


def test_optional_poll_failure_does_not_fail_update():
    # builder_rpc_url present makes the optional builder poll run; it
    # failing shouldn't flip update_successful (R1).
    sequencer = make_sequencer(builder_rpc_url="http://seq-0/builder")
    with patch(
        "op_conductor_ops.sequencer.requests.post",
        side_effect=fake_post_factory(failing_methods={"eth_getBlockByNumber"}),
    ):
        sequencer.update()
    assert sequencer.update_successful is True
    assert sequencer.builder_unsafe_l2_number is None


def test_fields_reset_between_polls():
    sequencer = make_sequencer()
    with patch(
        "op_conductor_ops.sequencer.requests.post",
        side_effect=fake_post_factory(),
    ):
        sequencer.update()
    assert sequencer.conductor_leader is True

    with patch(
        "op_conductor_ops.sequencer.requests.post",
        side_effect=fake_post_factory(failing_methods={"conductor_leader"}),
    ):
        sequencer.update()
    # A stale True from the previous successful poll must not survive a
    # poll that failed this time around (L-b).
    assert sequencer.conductor_leader is None
    assert sequencer.update_successful is False

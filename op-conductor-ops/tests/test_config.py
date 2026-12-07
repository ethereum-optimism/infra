import pytest

from op_conductor_ops.config import read_config


def _write(tmp_path, content):
    path = tmp_path / "config.toml"
    path.write_text(content)
    return str(path)


def test_managed_defaults_true(tmp_path):
    path = _write(
        tmp_path,
        """
        [networks.net]
        sequencers = ["seq-0"]

        [sequencers.seq-0]
        raft_addr = "seq-0:50050"
        conductor_rpc_url = "http://seq-0/conductor"
        node_rpc_url = "http://seq-0/node"
        voting = true
        """,
    )
    networks, _ = read_config(path)
    (sequencer,) = networks["net"].sequencers
    assert sequencer.managed is True


def test_unmanaged_member_can_omit_urls(tmp_path):
    path = _write(
        tmp_path,
        """
        [networks.net]
        sequencers = ["seq-0"]

        [sequencers.seq-0]
        raft_addr = "seq-0:50050"
        voting = true
        managed = false
        """,
    )
    networks, _ = read_config(path)
    (sequencer,) = networks["net"].sequencers
    assert sequencer.managed is False
    assert sequencer.conductor_rpc_url == ""
    assert sequencer.node_rpc_url == ""


def test_managed_member_requires_urls(tmp_path):
    path = _write(
        tmp_path,
        """
        [networks.net]
        sequencers = ["seq-0"]

        [sequencers.seq-0]
        raft_addr = "seq-0:50050"
        voting = true
        """,
    )
    with pytest.raises(ValueError, match="must set both"):
        read_config(path)


def test_managed_must_be_boolean(tmp_path):
    path = _write(
        tmp_path,
        """
        [networks.net]
        sequencers = ["seq-0"]

        [sequencers.seq-0]
        raft_addr = "seq-0:50050"
        conductor_rpc_url = "http://seq-0/conductor"
        node_rpc_url = "http://seq-0/node"
        voting = true
        managed = "false"
        """,
    )
    with pytest.raises(ValueError, match="must be a boolean"):
        read_config(path)


def test_dangling_sequencer_reference_raises_clear_error(tmp_path):
    path = _write(
        tmp_path,
        """
        [networks.net]
        sequencers = ["typo"]

        [sequencers.seq-0]
        raft_addr = "seq-0:50050"
        conductor_rpc_url = "http://seq-0/conductor"
        node_rpc_url = "http://seq-0/node"
        voting = true
        """,
    )
    with pytest.raises(ValueError, match="unknown sequencer 'typo'"):
        read_config(path)

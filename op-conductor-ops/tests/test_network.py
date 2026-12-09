from op_conductor_ops.network import Network
from op_conductor_ops.sequencer import Sequencer


def make_sequencer(sequencer_id, managed=True, conductor_leader=None, **overrides):
    sequencer = Sequencer(
        sequencer_id=sequencer_id,
        raft_addr=f"{sequencer_id}:50050",
        conductor_rpc_url=f"http://{sequencer_id}/conductor",
        node_rpc_url=f"http://{sequencer_id}/node",
        voting=True,
        managed=managed,
    )
    sequencer.conductor_leader = conductor_leader
    for key, value in overrides.items():
        setattr(sequencer, key, value)
    return sequencer


def test_managed_sequencers_filters_unmanaged():
    managed = make_sequencer("m0")
    unmanaged = make_sequencer("u0", managed=False)
    network = Network("net", [managed, unmanaged])
    assert network.managed_sequencers == [managed]
    assert network.has_unmanaged_members is True


def test_has_unmanaged_members_false_for_homogeneous_cluster():
    network = Network("net", [make_sequencer("m0"), make_sequencer("m1")])
    assert network.has_unmanaged_members is False


def test_find_conductor_leader_ignores_unmanaged():
    managed = make_sequencer("m0", conductor_leader=False)
    unmanaged = make_sequencer("u0", managed=False, conductor_leader=True)
    network = Network("net", [managed, unmanaged])
    # Only managed members are ever polled in real use, so an unmanaged
    # member reporting leader=True (which shouldn't happen) must still not
    # be picked up here.
    assert network.find_conductor_leader() is None


def test_find_conductor_leader_returns_managed_leader():
    leader = make_sequencer("m0", conductor_leader=True)
    follower = make_sequencer("m1", conductor_leader=False)
    network = Network("net", [leader, follower])
    assert network.find_conductor_leader() is leader


def test_managed_leader_known_true_when_all_managed_reported():
    network = Network(
        "net",
        [
            make_sequencer("m0", conductor_leader=False),
            make_sequencer("m1", conductor_leader=False),
            make_sequencer("u0", managed=False, conductor_leader=None),
        ],
    )
    # Every managed member explicitly reported non-leader; the unmanaged
    # member's unknown state doesn't count against this.
    assert network.managed_leader_known is True


def test_managed_leader_known_false_when_a_managed_poll_failed():
    network = Network(
        "net",
        [
            make_sequencer("m0", conductor_leader=False),
            make_sequencer("m1", conductor_leader=None),  # poll failed
        ],
    )
    assert network.managed_leader_known is False

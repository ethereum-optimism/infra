import pytest
import typer

from op_conductor_ops import cli
from op_conductor_ops.network import Network

VOTER = 0
NONVOTER = 1


class FakeSequencer:
    """Stands in for Sequencer with the state that bootstrap_cluster reads."""

    def __init__(self, sequencer_id, voting=True):
        self.sequencer_id = sequencer_id
        self.voting = voting
        self.update_successful = True
        self.sequencer_healthy = True
        self.sequencer_active = False
        self.conductor_active = False
        self.conductor_leader = False
        self.membership = []
        self.membership_calls = 0

    def update(self):
        pass

    def cluster_membership(self):
        self.membership_calls += 1
        return self.membership


def member(sequencer_id, suffrage=VOTER):
    return {"id": sequencer_id, "addr": f"{sequencer_id}:50050", "suffrage": suffrage}


@pytest.fixture
def cluster(monkeypatch):
    """A healthy three-sequencer network whose leader, seq-0, is sequencing.

    This is the state a retried bootstrap Job finds after its first attempt
    force-started the leader. Membership is set per test.
    """
    sequencers = [FakeSequencer(f"seq-{i}") for i in range(3)]
    leader = sequencers[0]
    leader.conductor_leader = True
    leader.sequencer_active = True
    network = Network("net", sequencers)
    network.update_successful = True
    monkeypatch.setattr(cli, "get_network", lambda name: network)

    calls = []
    monkeypatch.setattr(
        cli, "update_cluster_membership", lambda name: calls.append(("update", name))
    )
    monkeypatch.setattr(cli, "resume", lambda name: calls.append(("resume", name)))
    monkeypatch.setattr(
        cli,
        "force_active_sequencer",
        lambda *args, **kwargs: calls.append(("force", args)),
    )
    return network, leader, calls


@pytest.mark.parametrize("conductors_paused", [False, True])
def test_skips_when_membership_matches(cluster, conductors_paused):
    network, leader, calls = cluster
    leader.membership = [member(s.sequencer_id) for s in network.sequencers]
    for sequencer in network.sequencers:
        sequencer.conductor_active = not conductors_paused

    with pytest.raises(typer.Exit) as exit_info:
        cli.bootstrap_cluster("net")

    assert exit_info.value.exit_code == 0
    assert leader.membership_calls == 1
    # A bootstrapped cluster is left alone, including conductors an operator paused.
    assert calls == []


def test_finishes_bootstrap_when_only_the_leader_is_a_member(cluster):
    network, leader, calls = cluster
    leader.membership = [member(leader.sequencer_id)]

    cli.bootstrap_cluster("net")

    assert calls == [("update", "net"), ("resume", "net")]


def test_finishes_bootstrap_when_suffrage_differs(cluster):
    network, leader, calls = cluster
    leader.membership = [member(s.sequencer_id) for s in network.sequencers]
    leader.membership[2] = member("seq-2", suffrage=NONVOTER)

    cli.bootstrap_cluster("net")

    assert calls == [("update", "net"), ("resume", "net")]


def test_skips_when_a_nonvoter_is_configured_as_one(cluster):
    network, leader, calls = cluster
    network.sequencers[2].voting = False
    leader.membership = [member(s.sequencer_id) for s in network.sequencers]
    leader.membership[2] = member("seq-2", suffrage=NONVOTER)

    with pytest.raises(typer.Exit) as exit_info:
        cli.bootstrap_cluster("net")

    assert exit_info.value.exit_code == 0
    assert calls == []


def test_does_not_skip_without_a_leader(cluster):
    network, leader, calls = cluster
    leader.conductor_leader = False

    with pytest.raises(typer.Exit) as exit_info:
        cli.bootstrap_cluster("net")

    # Membership cannot be confirmed, so the bootstrap fails and the Job retries.
    assert exit_info.value.exit_code == 1
    assert calls == []

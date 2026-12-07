import concurrent.futures


class Network:
    def __init__(self, name, sequencers):
        self.name = name
        self.sequencers = sequencers
        self.update_successful = False

    def update(self):
        def _update(sequencer):
            sequencer.update()

        with concurrent.futures.ThreadPoolExecutor() as executor:
            list(executor.map(_update, self.sequencers))
        self.update_successful = all(
            sequencer.update_successful for sequencer in self.sequencers
        )

    def get_sequencer_by_id(self, sequencer_id: str):
        return next(
            (
                sequencer
                for sequencer in self.sequencers
                if sequencer.sequencer_id == sequencer_id
            ),
            None,
        )

    @property
    def managed_sequencers(self):
        return [sequencer for sequencer in self.sequencers if sequencer.managed]

    @property
    def has_unmanaged_members(self):
        return any(not sequencer.managed for sequencer in self.sequencers)

    @property
    def managed_leader_known(self):
        """True if every managed member successfully reported its conductor_leader
        status. If this is True and find_conductor_leader() is still None, the
        leader is confidently on the other operator's (unmanaged) side rather
        than simply unreachable."""
        return all(
            sequencer.conductor_leader is not None
            for sequencer in self.managed_sequencers
        )

    def find_conductor_leader(self):
        # Only managed members are polled, so only they can report
        # conductor_leader=True here. If the current leader is on the other
        # operator's side, this correctly returns None.
        return next(
            (
                sequencer
                for sequencer in self.managed_sequencers
                if sequencer.conductor_leader
            ),
            None,
        )

    def find_active_sequencer(self):
        return next(
            (
                sequencer
                for sequencer in self.managed_sequencers
                if sequencer.sequencer_active
            ),
            None,
        )

    def is_healthy(self):
        return all(sequencer.sequencer_healthy for sequencer in self.managed_sequencers)

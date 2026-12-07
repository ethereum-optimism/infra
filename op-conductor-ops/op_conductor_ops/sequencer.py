import concurrent.futures

import requests

from .utils import make_rpc_payload, print_error, print_warn, REQUEST_TIMEOUT


class Sequencer:
    def __init__(
        self,
        sequencer_id,
        raft_addr,
        conductor_rpc_url,
        node_rpc_url,
        voting,
        rollup_boost_rpc_url=None,
        builder_rpc_url=None,
        managed=True,
    ):
        self.sequencer_id = sequencer_id
        self.raft_addr = raft_addr
        self.conductor_rpc_url = conductor_rpc_url
        self.node_rpc_url = node_rpc_url
        self.rollup_boost_rpc_url = rollup_boost_rpc_url
        self.builder_rpc_url = builder_rpc_url
        self.voting = voting
        self.managed = managed
        self.conductor_active = None
        self.conductor_leader = None
        self.sequencer_healthy = None
        self.sequencer_active = None
        self.unsafe_l2_hash = None
        self.unsafe_l2_number = None
        self.builder_unsafe_l2_number = None
        self.builder_unsafe_l2_hash = None
        self.update_successful = False
        self.rollup_boost_execution_mode = None

    # Note: none of the _get_* methods below catch their own request/HTTP
    # errors - they let them propagate so update() can tell a successful poll
    # from a failed one (see update_successful). Catching and swallowing here
    # previously let a failed poll silently leave a stale value in place and
    # be reported as "successful".

    def _get_sequencer_active(self):
        resp = requests.post(
            self.node_rpc_url,
            json=make_rpc_payload("admin_sequencerActive"),
            timeout=REQUEST_TIMEOUT,
        )
        resp.raise_for_status()
        self.sequencer_active = resp.json()["result"]

    def _get_sequencer_healthy(self):
        resp = requests.post(
            self.conductor_rpc_url,
            json=make_rpc_payload("conductor_sequencerHealthy"),
            timeout=REQUEST_TIMEOUT,
        )
        resp.raise_for_status()
        self.sequencer_healthy = resp.json()["result"]

    def _get_conductor_active(self):
        resp = requests.post(
            self.conductor_rpc_url,
            json=make_rpc_payload("conductor_active"),
            timeout=REQUEST_TIMEOUT,
        )
        resp.raise_for_status()
        self.conductor_active = resp.json()["result"]

    def _get_conductor_leader(self):
        resp = requests.post(
            self.conductor_rpc_url,
            json=make_rpc_payload("conductor_leader"),
            timeout=REQUEST_TIMEOUT,
        )
        resp.raise_for_status()
        self.conductor_leader = resp.json()["result"]

    def _get_rollup_boost_execution_mode(self):
        resp = requests.post(
            self.rollup_boost_rpc_url,
            json=make_rpc_payload("debug_getExecutionMode"),
            timeout=REQUEST_TIMEOUT,
        )
        resp.raise_for_status()
        self.rollup_boost_execution_mode = resp.json()["result"]["execution_mode"]

    def _get_builder_unsafe_l2(self):
        resp = requests.post(
            self.builder_rpc_url,
            json=make_rpc_payload("eth_getBlockByNumber", ["latest", False]),
            timeout=REQUEST_TIMEOUT,
        )
        resp.raise_for_status()
        result = resp.json()["result"]
        self.builder_unsafe_l2_number = int(result["number"], 16)
        self.builder_unsafe_l2_hash = result["hash"]

    def _get_unsafe_l2(self):
        resp = requests.post(
            self.node_rpc_url,
            json=make_rpc_payload("optimism_syncStatus"),
            timeout=REQUEST_TIMEOUT,
        )
        resp.raise_for_status()
        result = resp.json()["result"]
        self.unsafe_l2_number = result["unsafe_l2"]["number"]
        self.unsafe_l2_hash = result["unsafe_l2"]["hash"]

    def cluster_membership(self):
        resp = requests.post(
            self.conductor_rpc_url,
            json=make_rpc_payload("conductor_clusterMembership"),
            timeout=REQUEST_TIMEOUT,
        )
        resp.raise_for_status()
        return resp.json()["result"]["servers"]

    def update(self):
        if not self.managed:
            # Unmanaged members belong to another operator and are not
            # reachable/pollable by this tool; leave status fields unset
            # (rendered as unknown) rather than issuing RPCs that would
            # just time out.
            self.update_successful = True
            return

        # Reset poll-derived fields so a failed poll can't leave a stale
        # value in place that looks like a fresh, successful result.
        self.conductor_active = None
        self.conductor_leader = None
        self.sequencer_healthy = None
        self.sequencer_active = None
        self.unsafe_l2_hash = None
        self.unsafe_l2_number = None
        self.builder_unsafe_l2_number = None
        self.builder_unsafe_l2_hash = None
        self.rollup_boost_execution_mode = None

        # Core polls determine update_successful (and therefore the safety
        # gates in cli.py that depend on it, e.g. bootstrap's "wait for all
        # sequencers to start"/"all healthy" conditions). The builder/
        # rollup-boost polls are optional, informational extras - a down
        # builder or rollup-boost endpoint shouldn't make conductor/op-node
        # look unreachable and stall a disaster-recovery bootstrap.
        core_functions = [
            self._get_conductor_active,
            self._get_conductor_leader,
            self._get_sequencer_healthy,
            self._get_sequencer_active,
            self._get_unsafe_l2,
        ]
        optional_functions = []
        if self.builder_rpc_url:
            optional_functions.append(self._get_builder_unsafe_l2)
        if self.rollup_boost_rpc_url:
            optional_functions.append(self._get_rollup_boost_execution_mode)

        # Submit core and optional polls to the same executor so an
        # unreachable optional endpoint (e.g. a down builder) doesn't add a
        # second round-trip's worth of latency on top of the core polls -
        # they all run concurrently, only the failure handling differs.
        core = set(core_functions)
        core_failures = []
        optional_failures = []
        with concurrent.futures.ThreadPoolExecutor() as executor:
            futures = {
                executor.submit(func): func
                for func in core_functions + optional_functions
            }
            for future in concurrent.futures.as_completed(futures):
                func = futures[future]
                try:
                    future.result()
                except Exception as e:
                    (core_failures if func in core else optional_failures).append(
                        (func, e)
                    )

        for func, e in core_failures:
            print_error(f"{self.sequencer_id}: {func.__name__} failed: {e}")
        for func, e in optional_failures:
            print_warn(f"{self.sequencer_id}: {func.__name__} failed: {e}")

        # A failed core poll must not be masked by a later successful one -
        # any core failure makes the whole update unsuccessful. Optional
        # poll failures don't affect update_successful; their fields stay
        # None (rendered as unknown) which is enough signal on its own.
        self.update_successful = not core_failures

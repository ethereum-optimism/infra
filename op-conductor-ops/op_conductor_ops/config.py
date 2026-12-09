from .network import Network
from .sequencer import Sequencer
import os
import toml


def read_config(config_path: str) -> tuple[dict[str, Sequencer], str]:
    config = toml.load(config_path)

    cert_path = config.get("cert_path", "")
    # Resolve relative cert paths against the config file's directory
    # (not the config filename itself — bare names like "toss.toml" have no '/').
    if cert_path and not os.path.isabs(cert_path):
        config_dir = os.path.dirname(os.path.abspath(config_path))
        cert_path = os.path.normpath(os.path.join(config_dir, cert_path))

    # load sequencers into a map
    sequencers = {}
    for name, seq_config in config["sequencers"].items():
        # Unmanaged members belong to another operator (e.g. a mixed
        # cross-operator cluster) and are not reachable or controllable by
        # this tool; default to managed for backward compatibility.
        managed = seq_config.get("managed", True)
        if not isinstance(managed, bool):
            raise ValueError(
                f"sequencers.{name}.managed must be a boolean, got {managed!r}"
            )

        # conductor/node RPC URLs are never used for an unmanaged member (it's
        # not polled or written to), so they're optional in that case. For a
        # managed member they're required, same as before.
        conductor_rpc_url = seq_config.get("conductor_rpc_url", "")
        node_rpc_url = seq_config.get("node_rpc_url", "")
        if managed and not (conductor_rpc_url and node_rpc_url):
            raise ValueError(
                f"sequencers.{name} is managed and must set both "
                "conductor_rpc_url and node_rpc_url"
            )

        sequencers[name] = Sequencer(
            sequencer_id=name,
            raft_addr=seq_config["raft_addr"],
            conductor_rpc_url=conductor_rpc_url,
            node_rpc_url=node_rpc_url,
            voting=seq_config["voting"],
            builder_rpc_url=seq_config.get("builder_rpc_url"),
            rollup_boost_rpc_url=seq_config.get("rollup_boost_debug_rpc_url"),
            managed=managed,
        )

    # Initialize network, with list of sequencers
    networks = {}
    for network_name, network_config in config["networks"].items():
        network_sequencers = []
        for seq_name in network_config["sequencers"]:
            if seq_name not in sequencers:
                raise ValueError(
                    f"networks.{network_name} references unknown sequencer "
                    f"'{seq_name}' (not defined under [sequencers])"
                )
            network_sequencers.append(sequencers[seq_name])
        networks[network_name] = Network(network_name, network_sequencers)

    return networks, cert_path

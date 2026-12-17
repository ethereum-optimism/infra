# op-conductor-ops

op-conductor-ops is a CLI tool for managing op-conductor sequencer clusters.

**WARNING!!! This tool can cause a network outage if used improperly. Please consult #pod-devinfra before using.**

## Setup

Requires [poetry](https://github.com/python-poetry/poetry).

Install the package and its dependencies with `poetry install`. This registers the
`op-conductor-ops` console script (see `[tool.poetry.scripts]` in `pyproject.toml`).

Recommended update to your .bashrc/zshrc:

1. `export CONDUCTOR_CONFIG="<path-to-op-conductor-ops-config.toml>"`

## Testing

Run `just lint` (black) and `just test` (pytest) before sending a PR. The test suite mocks
`requests.post` - no network access or real conductor/op-node is needed.

## Usage

After installing with `poetry install`, the tool is invoked with `poetry run op-conductor-ops`
(or just `op-conductor-ops` from within `poetry shell`), passing on any arguments.

### Example Usage

* Example usage with implicit config file with lookup at ./config.toml
```poetry run op-conductor-ops status <network-name>```

* Usage with explicit path to config and certificate
```poetry run op-conductor-ops -c ./<path>/config.toml --cert ./<path>/cacert.pem <command> <network-name>```

`status --verbose <network-name>` adds a per-sequencer Raft agreement table:

```sh
poetry run op-conductor-ops -c ./config.toml status --verbose <network-name>
```

Each row shows members and their live voter/nonvoter roles, how many configured
sequencers report the same membership, the observed leader, and how many report
that same leader. Membership agreement compares member IDs, Raft addresses and
roles, ignoring member order. Leader agreement compares ID and Raft address.
Counts include the queried sequencer and use all configured sequencers as the
denominator. Failed queries and unknown leaders show Unknown and never count as
agreement. Successful empty membership is shown as not joined.

Queries use read-only `conductor_clusterMembership` and `conductor_leaderWithID`
with `params: []`. A snapshot may show temporary disagreement during a join or
leader election. Plain `status` keeps the existing compact output and membership
checks. The command's `--verbose` flag is separate from the global logging flag
(`op-conductor-ops -v status <network-name>`).

## Example Configuration File: example.config.toml

This configuration file is used to set up the networks and sequencers for your application.

### Structure

The configuration file is divided into two main sections:

1. **Networks**: This section defines the networks that your application will use. There is an example network configuration (`op-network-1`) and a blank network configuration (`op-network-N`) for you to fill out.

2. **Sequencers**: This section defines the sequencers for each network. Again, there is an example sequencer configuration for `op-network-1` and a blank sequencer configuration for `op-network-N`.

Is is recommended to update the network name and sequencer names for your specifc configuration in the toml object declaration

### Config Usage

1. Copy this file to `config.toml` in your application's root directory.
2. Modify the example configurations or fill out the blank configurations as needed for your application.
3. Save the `config.toml` file and use it to configure your application's networks and sequencers.

Remember, the example configurations are provided for your convenience, but you should review and update them to match your specific requirements.

## Mixed (cross-operator) clusters

A sequencer can be marked `managed = false` when it belongs to another operator (e.g. a
cross-operator Raft cluster) and isn't reachable or controllable from here. It defaults to
`managed = true`, so existing configs don't need changes. For an unmanaged member,
`conductor_rpc_url`/`node_rpc_url` are optional since they're never used.

Unmanaged members are never polled or written to. Practically, this means:

- `status` shows unmanaged members (as configured) with unknown (❓) health/activity fields.
- Leader/health/active discovery only considers managed members. If every managed member
  explicitly reports it isn't leader, the leader is presumed to be on the other operator's
  side; if a managed member simply failed to respond, the leader's location is reported as
  unknown instead (it may just be a poll failure).
- `override-leader`, `remove-server`, `update-cluster-membership` and
  `set-rollup-boost-mode` refuse to target an unmanaged member, since leadership/membership
  changes are only issued by whichever side currently holds the leader, over its own access.
  `remove-server` additionally requires `--force` on a mixed cluster to remove a raft member
  that isn't in the local sequencer config, since it may be the other operator's member that
  simply hasn't been mirrored here.
- `transfer-leader` refuses an unmanaged target unless `--accept-unmanaged-risk` is passed
  (for a planned handback to the other operator), since its health/activity can't be
  verified from here - the usual health/active checks on the target are skipped in that
  case.
- `bootstrap-cluster`/`bootstrap-standby-cluster` refuse outright on a network with any
  unmanaged member - there is no bootstrap path for a mixed cluster from this tool.
- `halt-sequencer`/`force-active-sequencer` refuse outright on a mixed cluster unless
  `--accept-unmanaged-risk` is passed, since the other operator's conductor/sequencer state
  can't be verified from here. This is independent of `--force`, which only skips the
  pre-flight check that *our own* managed conductors are paused. On a mixed cluster,
  `force-active-sequencer` also requires the target to already be the raft leader
  (`conductor_leader` true), even with `--accept-unmanaged-risk`. This narrows but does not
  eliminate the risk of two sequencers producing blocks at once - raft leadership on our
  side doesn't prove the other operator's sequencer isn't already running (e.g. started
  manually, or with a paused/broken conductor), so confirm that independently before using
  `--accept-unmanaged-risk`. If quorum is lost and no member can become leader, see
  `override-leader`.

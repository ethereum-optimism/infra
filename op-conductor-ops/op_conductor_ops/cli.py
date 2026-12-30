#!/usr/bin/env python

import concurrent.futures
import os
import time
import requests
import logging
import concurrent.futures
from rich.console import Console
from rich.table import Table
from rich.text import Text
import typer
from typing_extensions import Annotated

from .config import read_config
from .utils import (
    make_rpc_payload,
    print_boolean,
    print_warn,
    print_error,
    PAUSE_RESUME_TIMEOUT,
    WRITE_TIMEOUT,
)

app = typer.Typer(
    help="CLI for managing OP Conductor sequencers. WARNING: This tool can cause a network outage if used improperly."
)

console = Console()
VERBOSE = False


@app.callback()
def load_config(
    cert: Annotated[
        str,
        typer.Option(
            "--cert",
            help="[Optional] Certificate file path for https. Takes precedece over cert_path config",
            envvar="CONDUCTOR_CERT",
        ),
    ] = "",
    config_path: Annotated[
        str,
        typer.Option(
            "--config",
            "-c",
            help="Path to config file.",
            envvar="CONDUCTOR_CONFIG",
        ),
    ] = "./config.toml",
    verbose: Annotated[
        int,
        typer.Option(
            "--verbose",
            "-v",
            help="Increase logging verbosity. Repeat for more detail (e.g., -vv).",
            envvar="CONDUCTOR_VERBOSE",
            count=True,
        ),
    ] = 0,
):
    # Map verbosity count to logging level
    if verbose == 0:
        log_level = logging.WARNING
    elif verbose == 1:
        log_level = logging.INFO
    else:  # 2 or more
        log_level = logging.DEBUG

    logging.basicConfig(level=log_level, format="%(levelname)s: %(message)s")
    logging.debug("Verbose logging enabled (level DEBUG).")
    logging.info("Informational logging enabled (level INFO).")

    try:
        networks, config_cert_path = read_config(config_path)
    except (ValueError, KeyError, OSError) as e:
        print_error(f"Failed to load config '{config_path}': {e}")
        raise typer.Exit(code=1)
    global NETWORKS
    NETWORKS = networks

    # Use the cert path from the command line if provided,
    # otherwise use the one from the config
    # Export the certificate for https connections
    cert_path = cert or config_cert_path
    if cert_path:
        os.environ["REQUESTS_CA_BUNDLE"] = cert_path
        os.environ["SSL_CERT_FILE"] = cert_path
        logging.info(f"Using certificate: {cert_path}")


def get_network(network: str):
    if network not in NETWORKS:
        typer.echo(f"Network must be one of {', '.join(NETWORKS.keys())}")
        raise typer.Exit(code=1)
    network_obj = NETWORKS[network]
    network_obj.update()
    return network_obj


@app.command()
def list_networks():
    """List all the networks in the config"""
    table = Table(
        "Networks",
    )
    for net in NETWORKS.keys():
        table.add_row(net)
    console.print(table)


@app.command()
def status(
    network: str,
    verbose: Annotated[
        bool, typer.Option("--verbose", help="Show per-sequencer Raft views.")
    ] = False,
):
    """Print the status of all sequencers in a network."""
    network_obj = get_network(network)
    sequencers = network_obj.sequencers

    # Check if any sequencer has a builder_rpc_url
    has_rollup_boost = any(getattr(s, "builder_rpc_url", None) for s in sequencers)

    # Define base columns
    columns = [
        "Sequencer ID",
        "Managed",
        "Active",
        "Healthy",
        "Leader",
        "Sequencing",
        "Voting",
        "Unsafe #",
        "Unsafe Hash",
    ]

    # Add rollup boost column if present
    if has_rollup_boost:
        logging.debug("sequencer has builder_rpc_url")
        columns.append("Bldr Synced")
        columns.append("RB Mode")

    table = Table(*columns)  # Unpack columns

    for sequencer in sequencers:
        # Base row data
        row_data = [
            sequencer.sequencer_id,
            print_boolean(sequencer.managed),
            print_boolean(sequencer.conductor_active),
            print_boolean(sequencer.sequencer_healthy),
            print_boolean(sequencer.conductor_leader),
            print_boolean(sequencer.sequencer_active),
            print_boolean(sequencer.voting),
            str(sequencer.unsafe_l2_number),
            str(sequencer.unsafe_l2_hash),
        ]
        # Add rollup boost data if the column exists
        if has_rollup_boost:
            if (
                sequencer.builder_unsafe_l2_number is None
                or sequencer.unsafe_l2_number is None
            ):
                row_data.append(print_boolean(None))
                row_data.append(print_boolean(None))
            else:
                logging.debug(
                    f"{sequencer.sequencer_id}.l2_unsafe_number: {sequencer.unsafe_l2_number}"
                )
                logging.debug(
                    f"{sequencer.sequencer_id}.builder_l2_unsafe_number: {sequencer.builder_unsafe_l2_number}"
                )
                builder_diff = (
                    2
                    > (sequencer.unsafe_l2_number - sequencer.builder_unsafe_l2_number)
                    > -1
                )
                logging.debug(f"builder diff: {builder_diff}")
                row_data.append(print_boolean(builder_diff))
                row_data.append(sequencer.rollup_boost_execution_mode)

        table.add_row(*row_data)  # Unpack row data

    console.print(table)

    if verbose:
        print_raft_status(network_obj)
        return

    leader = network_obj.find_conductor_leader()
    if leader is None:
        if network_obj.has_unmanaged_members and network_obj.managed_leader_known:
            print_warn(
                f"No managed member in network {network} reports itself as leader; "
                "the current leader is likely on the other operator's (unmanaged) side. "
                "Membership/voting status cannot be verified from here."
            )
        elif network_obj.has_unmanaged_members:
            print_warn(
                f"Could not determine the leader in network {network}: one or more "
                "managed members failed to respond, so this may be a poll "
                "failure rather than the other operator's side holding leadership."
            )
        else:
            print_warn(f"Could not find current leader in network {network}")
    else:
        display_correction = False
        membership = {x["id"]: x for x in leader.cluster_membership()}
        for sequencer in sequencers:
            if sequencer.sequencer_id in membership:
                if (
                    sequencer.managed
                    and int(not sequencer.voting)
                    != membership[sequencer.sequencer_id]["suffrage"]
                ):
                    print_error(
                        f": {sequencer.sequencer_id} does not have the correct voting status."
                    )
                    display_correction = True
                del membership[sequencer.sequencer_id]
            elif sequencer.managed:
                print_warn(f": {sequencer.sequencer_id} is not in the cluster")
                display_correction = True
            # An unmanaged member absent from the raft cluster is expected -
            # the other operator's membership isn't joined or verified here.
        for sequencer_id in membership:
            if network_obj.has_unmanaged_members:
                print_warn(
                    f": {sequencer_id} is in the cluster but not in the local sequencer "
                    "list - likely the other operator's member. It is not removed from "
                    "here."
                )
            else:
                print_warn(
                    f": {sequencer_id} is in the cluster but not in the sequencer list. Remove using 'remove-server' command."
                )
        if display_correction:
            print_warn("Run 'update-cluster-membership' to correct membership issues")


def print_raft_status(network_obj):
    def query(sequencer):
        results = {}
        errors = []
        for method in ("conductor_clusterMembership", "conductor_leaderWithID"):
            try:
                resp = requests.post(
                    sequencer.conductor_rpc_url,
                    json=make_rpc_payload(method),
                    timeout=10,
                )
                resp.raise_for_status()
                body = resp.json()
                if "error" in body:
                    raise ValueError(body["error"])
                results[method] = body["result"]
            except (requests.RequestException, ValueError, KeyError) as e:
                errors.append(f"{method}: {e}")
        return results, errors

    with concurrent.futures.ThreadPoolExecutor() as executor:
        views = list(executor.map(query, network_obj.sequencers))

    table = Table(
        "Conductor queried",
        "Membership view",
        "Members seen",
        "Member Raft addresses",
        "Roles seen",
        "Leader seen",
        "Leader Raft address",
        "Warnings",
        title=f"Raft views: {network_obj.name}",
        show_lines=True,
    )
    for column in table.columns:
        column.overflow = "fold"
    groups = {}
    leaders = {}
    configured = {s.sequencer_id: s for s in network_obj.sequencers}
    for sequencer, (results, errors) in zip(network_obj.sequencers, views):
        membership = results.get("conductor_clusterMembership")
        members = None if membership is None else membership["servers"]
        leader = results.get("conductor_leaderWithID") or {}
        leader_id = leader.get("id", "")
        leader_addr = leader.get("addr", "")
        warnings = list(errors)
        group = "Unknown"
        if members is not None:
            members = sorted(members, key=lambda member: member["id"])
            signature = tuple((m["id"], m["addr"], m["suffrage"]) for m in members)
            group = groups.setdefault(signature, f"View {len(groups) + 1}")
            member_ids = {m["id"] for m in members}
            if sequencer.sequencer_id not in member_ids:
                warnings.append("Queried conductor missing from membership")
            for member in members:
                config = configured.get(member["id"])
                if config is None:
                    warnings.append(f"{member['id']}: not in config")
                else:
                    if member["suffrage"] != int(not config.voting):
                        warnings.append(f"{member['id']}: voting differs from config")
                    if member["addr"] != config.raft_addr:
                        warnings.append(
                            f"{member['id']}: Raft address differs from config"
                        )
            if leader_id and leader_id not in member_ids:
                warnings.append("Leader not in membership (possibly overridden)")
            if leader_id and leader_addr:
                leaders.setdefault(group, set()).add((leader_id, leader_addr))
        if not leader_id or not leader_addr:
            warnings.append("Leader unknown; check before join rehearsal")
        table.add_row(
            Text(sequencer.sequencer_id),
            group,
            Text(
                "\n".join(m["id"] for m in members)
                if members
                else "Unknown" if members is None else "Empty"
            ),
            Text("\n".join(m["addr"] for m in members) if members else "—"),
            (
                "\n".join(
                    {0: "Voter", 1: "Nonvoter"}.get(
                        m["suffrage"], f"Unknown ({m['suffrage']})"
                    )
                    for m in members
                )
                if members
                else "—"
            ),
            Text(leader_id or "Unknown", style="" if leader_id else "bold yellow"),
            Text(leader_addr or "Unknown", style="" if leader_addr else "bold yellow"),
            Text("\n".join(warnings) or "—", style="bold yellow" if warnings else ""),
        )
    console.print(table)
    if len(groups) > 1:
        print_warn(
            f"{len(groups)} distinct Raft membership views observed. "
            "Separate clusters or inconsistent membership; check before joining."
        )
    for group, seen in leaders.items():
        if len(seen) > 1:
            print_warn(f"{group}: conductors disagree on leader ID/address")


@app.command()
def transfer_leader(
    network: str,
    sequencer_id: str,
    force: bool = False,
    accept_unmanaged_risk: bool = False,
):
    """Transfer leadership to a specific sequencer.

    To hand leadership to an unmanaged (other-operator) member - for example,
    a planned handback - pass --accept-unmanaged-risk. Its health/activity
    can't be verified from here, so the usual health/active checks on the
    target are skipped in that case.
    """
    network_obj = get_network(network)

    sequencer = network_obj.get_sequencer_by_id(sequencer_id)
    if sequencer is None:
        print_error(f"Sequencer ID {sequencer_id} not found in network {network}")
        raise typer.Exit(code=1)
    if not sequencer.managed and not accept_unmanaged_risk:
        print_error(
            f"Sequencer {sequencer_id} is not managed; its health and "
            "activity can't be verified from here. Pass --accept-unmanaged-risk "
            "to hand leadership to it anyway."
        )
        raise typer.Exit(code=1)
    if not sequencer.managed:
        print_warn(
            f"'{sequencer_id}' is not managed; proceeding because "
            "--accept-unmanaged-risk was passed. Its health/activity could not "
            "be verified before this transfer."
        )

    leader = network_obj.find_conductor_leader()
    if leader is None:
        if network_obj.has_unmanaged_members and network_obj.managed_leader_known:
            print_error(
                f"No managed member currently leads network {network}; "
                "leadership appears to be held by the other operator's side. "
                "Leadership/membership changes are only issued by whichever side holds "
                "the leader, over its own access - it cannot be transferred from here."
            )
            print_warn(
                f"Ask the other operator to run their own transfer to hand "
                f"leadership to '{sequencer_id}' (raft address: {sequencer.raft_addr})."
            )
        elif network_obj.has_unmanaged_members:
            print_error(
                f"Could not determine the leader in network {network}: one or more "
                "managed members failed to respond. Check connectivity before "
                "assuming the other operator's side holds leadership."
            )
        else:
            print_error(f"Could not find current leader in network {network}")
        raise typer.Exit(code=1)

    logging.debug(f"Found leader: {leader.sequencer_id} at {leader.conductor_rpc_url}")
    logging.debug(f"Target sequencer: {sequencer.sequencer_id} ({sequencer.raft_addr})")

    if sequencer.managed:
        # Local config is authoritative for our own members - it's what we
        # used to join them to the cluster in the first place.
        if sequencer.voting is False:
            print_error(f"Sequencer {sequencer_id} is not a voter")
            raise typer.Exit(code=1)
    else:
        # For an unmanaged target, local config doesn't reflect the other
        # operator's membership, so check live raft state instead. Any
        # malformed response (missing "id"/"suffrage" keys, an error body)
        # is treated the same as an unreachable one - refuse rather than
        # risk acting on a membership list we can't fully parse.
        try:
            membership = {m["id"]: m for m in leader.cluster_membership()}
            member = membership.get(sequencer_id)
            if member is not None:
                suffrage = member["suffrage"]
        except (requests.exceptions.RequestException, ValueError, KeyError) as e:
            print_error(
                f"Could not read live cluster membership to verify '{sequencer_id}' "
                f"is a voter ({e!r}); refusing to transfer leadership to it."
            )
            raise typer.Exit(code=1)
        if member is None:
            print_error(
                f"'{sequencer_id}' is not in the current raft membership; cannot "
                "transfer leadership to a server that hasn't joined the cluster."
            )
            raise typer.Exit(code=1)
        if suffrage != 0:
            print_error(
                f"'{sequencer_id}' is not a voter in the live raft membership "
                f"(suffrage={suffrage}); refusing to transfer leadership to it."
            )
            raise typer.Exit(code=1)

    if not force and sequencer.managed:
        if not sequencer.sequencer_healthy:
            print_error(
                f"Target sequencer {sequencer_id} is not healthy. To still perform the leadership transfer, please use --force."
            )
            raise typer.Exit(code=1)
        if not sequencer.conductor_active:
            print_error(
                f"Target sequencer {sequencer_id} conductor is paused. Please run 'resume' command first."
            )
            raise typer.Exit(code=1)
    if not force and not leader.conductor_active:
        print_error(
            f"Current leader {leader.sequencer_id} conductor is paused. Please run 'resume' command first."
        )
        raise typer.Exit(code=1)

    try:
        resp = requests.post(
            leader.conductor_rpc_url,
            json=make_rpc_payload(
                "conductor_transferLeaderToServer",
                params=[sequencer.sequencer_id, sequencer.raft_addr],
            ),
            timeout=WRITE_TIMEOUT,
        )
        resp.raise_for_status()
        body = resp.json()
    except (requests.exceptions.RequestException, ValueError) as e:
        print_error(
            f"Request to transfer leader to {sequencer_id} failed or timed out ({e}). "
            "Outcome is unknown - re-check 'status' before retrying."
        )
        raise typer.Exit(code=1)
    if "error" in body:
        # Log the full error response if verbose
        logging.debug(f"Error response body: {resp.text}")
        print_error(f"Failed to transfer leader to {sequencer_id}: {body['error']}")
        raise typer.Exit(code=1)

    typer.echo(f"Successfully transferred leader to {sequencer_id}")


def _pause_or_resume_one(sequencer, action: str):
    """conductor_pause/conductor_resume are local, non-raft operations, so they
    don't need the full WRITE_TIMEOUT - but the control loop they hand off to
    can be busy for a few seconds, so they get PAUSE_RESUME_TIMEOUT rather
    than the shorter plain-poll REQUEST_TIMEOUT. Each member is contacted in
    parallel so one slow/unreachable conductor doesn't delay an emergency
    pause/resume of the rest."""
    try:
        resp = requests.post(
            sequencer.conductor_rpc_url,
            json=make_rpc_payload(f"conductor_{action}"),
            timeout=PAUSE_RESUME_TIMEOUT,
        )
        resp.raise_for_status()
        body = resp.json()
        if "error" in body:
            return False, f"{body['error']}"
        return True, None
    except requests.exceptions.ConnectTimeout:
        # Never reached the conductor at all - distinct from a request that
        # got there and then the response was slow.
        return (
            False,
            f"connection timed out after {PAUSE_RESUME_TIMEOUT}s - the request "
            f"likely never reached the conductor; {action} is idempotent so "
            "it's safe to retry",
        )
    except requests.exceptions.Timeout:
        return (
            False,
            f"timed out after {PAUSE_RESUME_TIMEOUT}s - outcome unknown, "
            f"{action} is idempotent so it's safe to re-check 'status' and retry",
        )
    except (requests.exceptions.RequestException, ValueError) as e:
        return False, str(e)


def _unpaused_members(sequencers):
    """Describe each managed member that isn't confirmed paused, so the
    "not all paused" error says whether running `pause` would even help."""
    return [
        f"{s.sequencer_id} ("
        + ("active" if s.conductor_active is True else "unknown - poll failed")
        + ")"
        for s in sequencers
        if s.conductor_active is not False
    ]


def _pause_or_resume(network_obj, sequencers, action: str):
    error = False
    with concurrent.futures.ThreadPoolExecutor() as executor:
        futures = {
            executor.submit(_pause_or_resume_one, sequencer, action): sequencer
            for sequencer in sequencers
        }
        for future in concurrent.futures.as_completed(futures):
            sequencer = futures[future]
            ok, err = future.result()
            if ok:
                typer.echo(f"Successfully {action}d {sequencer.sequencer_id}")
            else:
                print_error(f"Failed to {action} {sequencer.sequencer_id}: {err}")
                error = True
    if error:
        raise typer.Exit(code=1)


@app.command()
def pause(network: str, sequencer_id: str = None):
    """Pause all conductors.
    If --sequencer-id is provided, only pause conductor for that sequencer.
    """
    network_obj = get_network(network)
    sequencers = network_obj.managed_sequencers

    if sequencer_id is not None:
        sequencer = network_obj.get_sequencer_by_id(sequencer_id)
        if sequencer is None:
            print_error(f"Sequencer ID {sequencer_id} not found in network {network}")
            raise typer.Exit(code=1)
        if not sequencer.managed:
            print_error(
                f"Sequencer {sequencer_id} is not managed; "
                "its conductor cannot be paused from here."
            )
            raise typer.Exit(code=1)
        sequencers = [sequencer]

    _pause_or_resume(network_obj, sequencers, "pause")


@app.command()
def resume(network: str, sequencer_id: str = None):
    """Resume all conductors.
    If --sequencer-id is provided, only resume conductor for that sequencer.
    """
    network_obj = get_network(network)
    sequencers = network_obj.managed_sequencers

    if sequencer_id is not None:
        sequencer = network_obj.get_sequencer_by_id(sequencer_id)
        if sequencer is None:
            print_error(f"sequencer ID {sequencer_id} not found in network {network}")
            raise typer.Exit(code=1)
        if not sequencer.managed:
            print_error(
                f"Sequencer {sequencer_id} is not managed; "
                "its conductor cannot be resumed from here."
            )
            raise typer.Exit(code=1)
        sequencers = [sequencer]

    _pause_or_resume(network_obj, sequencers, "resume")


@app.command()
def override_leader(
    network: str, sequencer_id: str, remove: bool = False, y: bool = False
):
    """Override the conductor_leader response for a sequencer to True. To remove the override, please use --remove.
    If you want this command to be un-interactive, please use it with --y.
    Note that this does not affect consensus and it should only be used for disaster recovery purposes.
    """
    network_obj = get_network(network)
    sequencer = network_obj.get_sequencer_by_id(sequencer_id)
    if sequencer is None:
        print_error(f"sequencer ID {sequencer_id} not found in network {network}")
        raise typer.Exit(code=1)
    if not sequencer.managed:
        print_error(
            f"Sequencer {sequencer_id} is not managed; "
            "its leader override cannot be set from here."
        )
        raise typer.Exit(code=1)

    if remove:
        if y:
            print_warn(
                "You are trying to remove the override. This would require you to explicitly restart op-node."
            )
        else:
            typer.echo(
                "Note: you are trying to remove the override. This would require you to explicitly restart op-node."
            )
            typer.echo(
                "Please be carefully sure of that and proceed by entering 'y' or exit by entering 'n':"
            )
            user_input = input().lower()
            if user_input not in ["y", "n"]:
                print_error("Wrong input provided")
                raise typer.Exit(code=1)
            if user_input == "n":
                raise typer.Exit(code=0)

    try:
        resp = requests.post(
            sequencer.conductor_rpc_url,
            json=make_rpc_payload("conductor_overrideLeader", [not remove]),
            timeout=WRITE_TIMEOUT,
        )
        resp.raise_for_status()
        body = resp.json()
    except (requests.exceptions.RequestException, ValueError) as e:
        print_error(
            f"Request to override conductor leader status for {sequencer_id} failed "
            f"or timed out ({e}). Outcome is unknown - re-check 'status' before retrying."
        )
        raise typer.Exit(code=1)
    if "error" in body:
        print_error(
            f"Failed to override conductor leader status for {sequencer_id}: {body['error']}"
        )
        raise typer.Exit(code=1)

    if not remove:
        try:
            resp = requests.post(
                sequencer.node_rpc_url,
                json=make_rpc_payload("admin_overrideLeader"),
                timeout=WRITE_TIMEOUT,
            )
            resp.raise_for_status()
            body = resp.json()
        except (requests.exceptions.RequestException, ValueError) as e:
            print_error(
                f"Request to override sequencer leader status for {sequencer_id} failed "
                f"or timed out ({e}). The conductor override already succeeded - outcome "
                "on the node is unknown, re-check 'status' before retrying."
            )
            raise typer.Exit(code=1)
        if "error" in body:
            print_error(
                f"Failed to override sequencer leader status for {sequencer_id}: {body['error']}"
            )
            raise typer.Exit(code=1)

    typer.echo(f"Successfully overrode leader for {sequencer_id} to {not remove}")
    if remove:
        typer.echo(
            "As you provided --remove, do remember to restart the op-node pod to remove the leadership-override from it."
        )


@app.command()
def remove_server(network: str, sequencer_id: str, force: bool = False):
    """Remove a sequencer from the cluster.

    On a mixed cluster, --force is required to remove a raft member that
    isn't in the local sequencer config, since it may be the other
    operator's member that simply hasn't been mirrored here. It has no
    effect otherwise (removing a member explicitly marked unmanaged is
    always refused, with or without --force - this tool never changes the
    other operator's cluster membership)."""
    network_obj = get_network(network)

    leader = network_obj.find_conductor_leader()
    if leader is None:
        print_error(f"Could not find current leader in network {network}")
        raise typer.Exit(code=1)

    sequencer = network_obj.get_sequencer_by_id(sequencer_id)
    if sequencer is None:
        membership = {x["id"]: x for x in leader.cluster_membership()}
        if sequencer_id not in membership:
            print_error(f"sequencer ID {sequencer_id} not found in network {network}")
            raise typer.Exit(code=1)
        if network_obj.has_unmanaged_members and not force:
            print_error(
                f"'{sequencer_id}' is in the raft cluster but not in the local sequencer "
                "config, and this network has unmanaged (other-operator) members. "
                "Refusing to remove it without --force, to avoid removing the other "
                "operator's member."
            )
            raise typer.Exit(code=1)
    elif not sequencer.managed:
        print_error(
            f"Sequencer {sequencer_id} is not managed; "
            "this tool does not change the other operator's cluster membership."
        )
        raise typer.Exit(code=1)

    try:
        resp = requests.post(
            leader.conductor_rpc_url,
            json=make_rpc_payload("conductor_removeServer", params=[sequencer_id, 0]),
            timeout=WRITE_TIMEOUT,
        )
        resp.raise_for_status()
        body = resp.json()
    except (requests.exceptions.RequestException, ValueError) as e:
        print_error(
            f"Request to remove {sequencer_id} failed or timed out ({e}). "
            "Outcome is unknown - re-check 'status' before retrying."
        )
        raise typer.Exit(code=1)
    if "error" in body:
        print_error(f"Failed to remove {sequencer_id}: {body['error']}")
        raise typer.Exit(code=1)

    typer.echo(f"Successfully removed {sequencer_id}")


@app.command()
def update_cluster_membership(network: str):
    """Update the cluster membership to match the sequencer configuration."""
    network_obj = get_network(network)

    sequencers = network_obj.managed_sequencers

    leader = network_obj.find_conductor_leader()
    if leader is None:
        if network_obj.has_unmanaged_members and network_obj.managed_leader_known:
            print_error(
                f"No managed member currently leads network {network}; "
                "leadership appears to be held by the other operator's side, so "
                "membership can't be read or updated from here."
            )
        elif network_obj.has_unmanaged_members:
            print_error(
                f"Could not determine the leader in network {network}: one or more "
                "managed members failed to respond. Check connectivity before "
                "assuming the other operator's side holds leadership."
            )
        else:
            print_error(f"Could not find current leader in network {network}")
        raise typer.Exit(code=1)

    if network_obj.has_unmanaged_members:
        typer.echo(
            "Skipping unmanaged (other-operator) members; "
            "this tool does not change the other operator's cluster membership."
        )

    membership = {x["id"]: x for x in leader.cluster_membership()}

    error = False
    for sequencer in sequencers:
        if sequencer.sequencer_id in membership:
            if (
                int(not sequencer.voting)
                != membership[sequencer.sequencer_id]["suffrage"]
            ):
                typer.echo(
                    f"Removing {sequencer.sequencer_id} from cluster to update voting status"
                )
                remove_server(network, sequencer.sequencer_id)
        method = (
            "conductor_addServerAsVoter"
            if sequencer.voting
            else "conductor_addServerAsNonvoter"
        )
        try:
            resp = requests.post(
                leader.conductor_rpc_url,
                json=make_rpc_payload(
                    method,
                    params=[sequencer.sequencer_id, sequencer.raft_addr, 0],
                ),
                timeout=WRITE_TIMEOUT,
            )
            resp.raise_for_status()
            body = resp.json()
            if "error" in body:
                raise Exception(body["error"])
            typer.echo(
                f"Successfully added {sequencer.sequencer_id} as {'voter' if sequencer.voting else 'non-voter'}"
            )
        except Exception as e:
            print_warn(
                f"Failed to add {sequencer.sequencer_id} as {'voter' if sequencer.voting else 'non-voter'}: {e}"
            )
            error = True
    if error:
        raise typer.Exit(code=1)


@app.command()
def halt_sequencer(
    network: str, force: bool = False, accept_unmanaged_risk: bool = False
):
    """Halts the currently active sequencer.

    --force only skips the "all our own conductors are paused" pre-flight
    check. On a mixed cluster, --accept-unmanaged-risk is also required,
    since the other operator's conductor/sequencer state can't be verified
    from here - the two flags are independent.
    """
    network_obj = get_network(network)
    sequencers = network_obj.managed_sequencers

    if network_obj.has_unmanaged_members:
        print_warn(
            f"Network {network} has unmanaged (other-operator) members; their "
            "conductor/sequencer state cannot be verified from here."
        )
        if not accept_unmanaged_risk:
            print_error(
                "Refusing to halt the sequencer on a mixed cluster without "
                "--accept-unmanaged-risk: the other operator's conductor could "
                "still be active, and halting may not be safe or have the "
                "intended effect."
            )
            raise typer.Exit(code=1)

    # Require each managed conductor to have explicitly reported paused=True;
    # a conductor whose poll failed (None) must not be counted as paused.
    all_conductors_paused = all(
        sequencer.conductor_active is False for sequencer in sequencers
    )
    if not all_conductors_paused and not force:
        offenders = ", ".join(_unpaused_members(sequencers))
        print_error(
            f"Not all conductors were found to be paused: {offenders}. If any are "
            "listed as 'unknown - poll failed', running `pause` won't fix that - "
            "check connectivity to that member first. Otherwise, run `pause` or "
            "use --force to override this check."
        )
        raise typer.Exit(code=1)

    active_sequencer = network_obj.find_active_sequencer()
    if active_sequencer is None:
        if network_obj.has_unmanaged_members:
            print_error(
                f"Could not find an active managed sequencer in network {network}; "
                "it may be active on the other operator's (unmanaged) side instead."
            )
        else:
            print_error(f"Could not find an active sequencer in the network: {network}")
        raise typer.Exit(code=1)

    try:
        resp = requests.post(
            active_sequencer.node_rpc_url,
            json=make_rpc_payload(
                method="admin_stopSequencer",
                params=[],
            ),
            timeout=WRITE_TIMEOUT,
        )
        resp.raise_for_status()
        body = resp.json()
    except (requests.exceptions.RequestException, ValueError) as e:
        print_error(
            f"Request to halt {active_sequencer.sequencer_id} failed or timed out "
            f"({e}). Outcome is unknown - re-check 'status' before retrying."
        )
        raise typer.Exit(code=1)
    if "error" in body:
        print_error(
            f"Failed to halt the active sequencer {active_sequencer.sequencer_id}: {body['error']}"
        )
        raise typer.Exit(code=1)
    typer.echo(
        f"Successfully halted the active sequencer: {active_sequencer.sequencer_id}"
    )


@app.command()
def force_active_sequencer(
    network: str,
    sequencer_id: str,
    force: bool = False,
    accept_unmanaged_risk: bool = False,
):
    """Forces a sequencer to become active using stop/start.

    --force only skips the "all our own conductors are paused" pre-flight
    check. On a mixed cluster, --accept-unmanaged-risk is also required,
    since the other operator's sequencer state can't be verified from here -
    the two flags are independent. Even with --accept-unmanaged-risk, the
    target must already be the raft leader on a mixed cluster. This narrows
    but does not eliminate the equivocation risk: raft leadership on our side
    doesn't prove the other operator's sequencer isn't already running (e.g.
    started manually, or with a paused/broken conductor) - confirm that
    independently before using --accept-unmanaged-risk. If quorum is lost and
    no member is leader, see 'override-leader' instead.
    """
    network_obj = get_network(network)
    sequencer = network_obj.get_sequencer_by_id(sequencer_id)
    if sequencer is None:
        typer.echo(f"sequencer ID {sequencer_id} not found in network {network}")
        raise typer.Exit(code=1)
    if not sequencer.managed:
        print_error(
            f"Sequencer {sequencer_id} is not managed; "
            "it cannot be started from here."
        )
        raise typer.Exit(code=1)

    if network_obj.has_unmanaged_members:
        print_warn(
            f"Network {network} has unmanaged (other-operator) members; their "
            "conductor/sequencer state cannot be verified from here."
        )
        if not accept_unmanaged_risk:
            print_error(
                "Refusing to force an active sequencer on a mixed cluster without "
                "--accept-unmanaged-risk: the other operator's sequencer could "
                "still be active, and forcing may start a second sequencer "
                "producing blocks at once."
            )
            raise typer.Exit(code=1)
        if not sequencer.conductor_leader:
            poll_status = (
                "unknown - poll failed"
                if sequencer.conductor_leader is None
                else "false"
            )
            print_error(
                f"'{sequencer_id}' is not currently the raft leader "
                f"(conductor_leader is {poll_status}). Refusing to force it "
                "active on a mixed cluster even with --accept-unmanaged-risk: "
                "this reduces, but doesn't eliminate, the risk of starting a "
                "second sequencer alongside one the other operator already "
                "has running. If quorum is lost and no member can become "
                "leader, 'override-leader' on this sequencer may let it report "
                "itself as leader - confirm with 'status' before retrying."
            )
            raise typer.Exit(code=1)

    # Pre-flight check: Ensure all managed conductors are paused. (Unmanaged
    # conductors' state is unknown and not covered by this check - see the
    # mixed-cluster warning above.) A conductor whose poll failed (None) must
    # not be counted as paused.
    sequencers = network_obj.managed_sequencers
    all_paused = all(s.conductor_active is False for s in sequencers)
    if not all_paused and not force:
        offenders = ", ".join(_unpaused_members(sequencers))
        print_error(
            f"Not all conductors are paused: {offenders}. If any are listed as "
            "'unknown - poll failed', running `pause` won't fix that - check "
            "connectivity to that member first. Otherwise, run `pause` or use "
            "--force to override this check."
        )
        raise typer.Exit(code=1)

    hash = sequencer.unsafe_l2_hash

    active_sequencer = network_obj.find_active_sequencer()
    if active_sequencer:
        typer.echo(f"Stopping {active_sequencer.sequencer_id}")
        try:
            resp = requests.post(
                active_sequencer.node_rpc_url,
                json=make_rpc_payload("admin_stopSequencer", params=[]),
                timeout=WRITE_TIMEOUT,
            )
            resp.raise_for_status()
            body = resp.json()
        except (requests.exceptions.RequestException, ValueError) as e:
            print_error(
                f"Request to stop {active_sequencer.sequencer_id} failed or timed "
                f"out ({e}). Outcome is unknown - re-check 'status' before retrying "
                "rather than starting another sequencer blind."
            )
            raise typer.Exit(code=1)
        if "error" in body:
            typer.echo(
                f"Failed to stop {active_sequencer.sequencer_id}: {body['error']}"
            )
            raise typer.Exit(code=1)
        hash = body["result"]

    if not hash:
        typer.echo("Failed to get a hash to start sequencer")
        raise typer.Exit(code=1)

    # sleep for a bit to allow sequencer to catch up
    time.sleep(1)

    # start sequencer
    typer.echo(f"Starting {sequencer_id} with hash {hash}")
    try:
        resp = requests.post(
            sequencer.node_rpc_url,
            json=make_rpc_payload("admin_startSequencer", params=[hash]),
            timeout=WRITE_TIMEOUT,
        )
        resp.raise_for_status()
        body = resp.json()
    except (requests.exceptions.RequestException, ValueError) as e:
        print_error(
            f"Request to start {sequencer_id} failed or timed out ({e}). "
            "Outcome is unknown - re-check 'status' before retrying."
        )
        raise typer.Exit(code=1)
    if "error" in body:
        typer.echo(f"Failed to start {sequencer_id}: {body['error']}")
        raise typer.Exit(code=1)

    typer.echo(f"Successfully forced {sequencer_id} to become active")


@app.command()
def set_rollup_boost_mode(network: str, sequencer_id: str, mode: str):
    """Set the rollup-boost mode: disabled, enabled, or dry_run."""
    network_obj = get_network(network)

    sequencer = network_obj.get_sequencer_by_id(sequencer_id)

    if mode not in ["disabled", "enabled", "dry_run"]:
        print_error(
            f"Invalid mode: {mode}. Please use 'disabled', 'enabled', or 'dry_run'."
        )
        raise typer.Exit(code=1)

    if sequencer is None:
        print_error(f"Sequencer ID {sequencer_id} not found in network {network}")
        raise typer.Exit(code=1)
    if not sequencer.managed:
        print_error(
            f"Sequencer {sequencer_id} is not managed; "
            "its rollup-boost mode cannot be set from here."
        )
        raise typer.Exit(code=1)

    if getattr(sequencer, "rollup_boost_rpc_url", None) is None:
        print_error(f"Sequencer {sequencer_id} does not have a rollup-boost RPC URL")
        raise typer.Exit(code=1)

    try:
        resp = requests.post(
            sequencer.rollup_boost_rpc_url,
            json=make_rpc_payload(
                "debug_setExecutionMode",
                params=[{"execution_mode": mode}],
            ),
            timeout=WRITE_TIMEOUT,
        )
        resp.raise_for_status()
        body = resp.json()
    except (requests.exceptions.RequestException, ValueError) as e:
        print_error(
            f"Request to set execution mode for {sequencer_id} failed or timed out "
            f"({e}). Outcome is unknown - re-check before retrying."
        )
        raise typer.Exit(code=1)
    if "error" in body:
        # Log the full error response if verbose
        logging.debug(f"Error response body: {resp.text}")
        print_error(f"Failed to set execution mode for {sequencer_id}: {body['error']}")
        raise typer.Exit(code=1)

    typer.echo(f"Successfully updated execution mode to {mode} on {sequencer_id}")


def _refuse_if_mixed_cluster(network_obj, network: str):
    """Bootstrapping a mixed cross-operator cluster from here isn't supported;
    the cluster must already exist and be joined by each side independently."""
    if network_obj.has_unmanaged_members:
        print_error(
            f"Network {network} has unmanaged (other-operator) members. "
            "Bootstrapping a mixed cross-operator cluster from here is not supported; "
            "the cluster must already exist and be joined by each side independently."
        )
        raise typer.Exit(code=1)


def wait_for_condition(
    description, condition_func, timeout_seconds=300, retry_seconds=10, update_func=None
):
    """Wait for a condition to be met, with timeout.

    Args:
        description: Description of what we're waiting for (used in messages)
        condition_func: Function that returns True when condition is met
        timeout_seconds: Maximum time to wait in seconds (default: 5 minutes)
        retry_seconds: Time between retries in seconds (default: 10 seconds)
        update_func: Optional function to call before checking condition

    Returns:
        True if condition was met, raises typer.Exit if timeout occurs
    """
    start_time = time.time()
    while not condition_func():
        if time.time() - start_time > timeout_seconds:
            print_error(
                f"Timed out waiting for {description} after {timeout_seconds//60} minutes."
            )
            raise typer.Exit(code=1)
        typer.echo(f"Waiting {retry_seconds} seconds for {description}...")
        time.sleep(retry_seconds)
        if update_func:
            update_func()
    return True


@app.command()
def bootstrap_cluster(
    network: str,
    sequencer_start_timeout: Annotated[
        int,
        typer.Option(
            "--sequencer-start-timeout",
            help="Timeout for sequencer start in seconds. Default is 300 seconds.",
            envvar="BOOTSTRAP_SEQUENCER_START_TIMEOUT",
        ),
    ] = 300,
    sequencer_healthy_timeout: Annotated[
        int,
        typer.Option(
            "--sequencer-healthy-timeout",
            help="Timeout for sequencer healthy in seconds. Default is 300 seconds.",
            envvar="BOOTSTRAP_SEQUENCER_HEALTHY_TIMEOUT",
        ),
    ] = 300,
):
    """Bootstraps a new cluster.

    This is for bootstrapping a new sequencer cluster starting from genesis, or for disaster recovery on a failed cluster.
    It will not work if the cluster is already healthy or conductor is active.
    """
    network_obj = get_network(network)

    _refuse_if_mixed_cluster(network_obj, network)

    wait_for_condition(
        "all sequencers to start",
        lambda: network_obj.update_successful,
        update_func=network_obj.update,
        timeout_seconds=sequencer_start_timeout,
        retry_seconds=10,
    )

    typer.echo("All sequencers are running. Bootstrapping cluster...")

    # abort if all sequencer are already healthy and one sequencer is active
    if network_obj.is_healthy() and any(
        sequencer.sequencer_active for sequencer in network_obj.sequencers
    ):
        typer.echo("All sequencers are already healthy. Skipping bootstrap.")
        raise typer.Exit(code=0)

    leader = network_obj.find_conductor_leader()
    if leader is None:
        print_error(f"Could not find current leader in network {network}")
        raise typer.Exit(code=1)

    if leader.conductor_active:
        print_error("Current leader is active. Please pause conductor first.")
        raise typer.Exit(code=1)

    for sequencer in network_obj.sequencers:
        if sequencer.sequencer_id != leader.sequencer_id and sequencer.sequencer_active:
            print_error(
                f"Sequencer {sequencer.sequencer_id} is active even though its not the leader. Please stop it first."
            )
            raise typer.Exit(code=1)

    if not leader.sequencer_active:
        typer.echo(
            f"Current leader {leader.sequencer_id} is not sequencing. Forcing it to start..."
        )
        force_active_sequencer(network, leader.sequencer_id, force=True)

    wait_for_condition(
        "all sequencers to be healthy",
        lambda: network_obj.is_healthy(),
        update_func=network_obj.update,
        timeout_seconds=sequencer_healthy_timeout,
        retry_seconds=10,
    )

    typer.echo("All sequencers are healthy. Updating cluster membership...")

    update_cluster_membership(network)

    typer.echo("Cluster membership updated. Resuming conductors.")

    resume(network)

    typer.echo("Conductors resumed. Bootstrap complete.")


@app.command()
def bootstrap_standby_cluster(
    network: str,
    sequencer_start_timeout: Annotated[
        int,
        typer.Option(
            "--sequencer-start-timeout",
            help="Timeout for sequencer start in seconds. Default is 300 seconds.",
            envvar="BOOTSTRAP_SEQUENCER_START_TIMEOUT",
        ),
    ] = 300,
):
    """Bootstraps a new cluster in standby mode.

    Forms the raft cluster across all conductor/sequencer pairs but leaves every
    conductor paused and does not start a sequencer. Intended for standing up a
    new set of nodes that will follow an existing network as verifiers, ready to
    take over sequencing later via `resume` and `force-active-sequencer`.

    Preconditions:
    - All sequencer/conductor RPCs reachable.
    - No sequencer is currently active.
    - All conductors are paused.
    - Exactly one conductor was started with raftBootstrap=true and reports itself
      as leader.
    """
    network_obj = get_network(network)

    _refuse_if_mixed_cluster(network_obj, network)

    wait_for_condition(
        "all conductor/sequencer RPCs to become reachable",
        lambda: network_obj.update_successful,
        update_func=network_obj.update,
        timeout_seconds=sequencer_start_timeout,
        retry_seconds=10,
    )

    typer.echo("All RPCs reachable. Bootstrapping standby cluster...")

    for sequencer in network_obj.sequencers:
        if sequencer.sequencer_active:
            print_error(
                f"Sequencer {sequencer.sequencer_id} is active; "
                f"bootstrap-standby-cluster expects all sequencers paused / verifier-only."
            )
            raise typer.Exit(code=1)

    for sequencer in network_obj.sequencers:
        if sequencer.conductor_active:
            print_error(
                f"Conductor for {sequencer.sequencer_id} is not paused. "
                f"bootstrap-standby-cluster requires all conductors paused. "
                f"Please run the `pause` command first."
            )
            raise typer.Exit(code=1)

    leader = network_obj.find_conductor_leader()
    if leader is None:
        print_error(f"Could not find current leader in network {network}")
        raise typer.Exit(code=1)

    typer.echo(
        f"Found bootstrapped leader: {leader.sequencer_id}. Updating cluster membership..."
    )

    update_cluster_membership(network)

    typer.echo(
        "Standby cluster formed. All conductors remain paused; no sequencer started. "
        "Use `resume` and `force-active-sequencer` when ready to take over sequencing."
    )


if __name__ == "__main__":
    app()

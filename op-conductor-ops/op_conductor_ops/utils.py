from rich import print

# Default timeout (seconds) for read/poll RPC calls, so an unreachable member
# (e.g. an unmanaged cross-operator conductor) fails fast instead of hanging.
REQUEST_TIMEOUT = 5

# Timeout (seconds) for write/raft RPC calls (leadership transfer, membership
# changes, sequencer start/stop). These can legitimately take longer than a
# poll - especially across operators - so they get more room before we give
# up and report the outcome as unknown.
WRITE_TIMEOUT = 30

# Timeout (seconds) for conductor_pause/conductor_resume. These are local,
# non-raft calls (so they don't need the full WRITE_TIMEOUT), but the
# control loop they hand off to can be busy for longer than a plain status
# poll, so they get a bit more room than REQUEST_TIMEOUT.
PAUSE_RESUME_TIMEOUT = 15


def print_boolean(value):
    if value is None:
        return "❓"
    return "✅" if value else "❌"


def make_rpc_payload(method: str, params: list = None):
    if params is None:
        params = []
    return {
        "id": 1,
        "jsonrpc": "2.0",
        "method": method,
        "params": params,
    }


def print_error(msg: str):
    print(f"[bold red]ERROR![/bold red] {msg}")


def print_warn(msg: str):
    print(f"[bold yellow]WARNING![/bold yellow] {msg}")

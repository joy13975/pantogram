import base64
import ctypes
import errno
import fcntl
import hashlib
import json
import os
import plistlib
import shutil
import sqlite3
import subprocess
import sys
import time
import unicodedata
import urllib.error
import urllib.request
from contextlib import closing
from datetime import UTC, datetime
from pathlib import Path


class SessionDatabaseError(RuntimeError):
    pass


def quota_reset_label(value):
    if value is None:
        return 'reset time not reported'
    date = datetime.fromisoformat(value) if isinstance(value, str) else datetime.fromtimestamp(value, UTC)
    return f'resets {date.astimezone():%b %d %H:%M %Z}'


def quota_window(label, used, reset):
    return f'{label}: {used:.1f}% used ({quota_reset_label(reset)})'


def session_rows(path, query, identities):
    try:
        with closing(sqlite3.connect(path.as_uri() + '?mode=ro', uri=True, timeout=2)) as db:
            return db.execute(query, identities).fetchall()
    except sqlite3.Error as error:
        raise SessionDatabaseError(f'{path}: {error}') from error


def live_sessions(home):
    sessions = {}
    for path in (home / '.claude/sessions').glob('*.json'):
        try:
            entry = json.loads(path.read_text())
            os.kill(entry['pid'], 0)
        except (FileNotFoundError, ProcessLookupError):
            continue
        sessions[entry['sessionId']] = entry
    records = [entry for entry in sessions.values() if entry.get('procStart')]
    if records:
        query = subprocess.run(['ps', '-p', ','.join(str(entry['pid']) for entry in records), '-o', 'pid=,lstart=,args='], capture_output=True, text=True, check=False, timeout=5, env={**os.environ, 'LC_ALL': 'C', 'TZ': 'UTC'})
        if query.returncode and query.stderr.strip():
            raise OSError('Cannot inspect Claude session processes: ' + query.stderr.strip())
        starts = {}
        for line in query.stdout.splitlines():
            pid, *fields = line.split(maxsplit=6)
            if '--bg-spare' not in fields[-1]:
                starts[int(pid)] = ' '.join(fields[:5])
        sessions = {session: entry for session, entry in sessions.items() if not entry.get('procStart') or starts.get(entry['pid']) == ' '.join(entry['procStart'].split())}
    for entry in sessions.values():
        entry.update(client='Claude Code', current=True, agent=entry.get('kind') == 'bg')
        status = entry.get('status')
        if status in ('busy', 'working', 'running'):
            entry['status'] = 'busy'
        elif status in ('idle', 'shell', 'waiting'):
            entry['status'] = 'idle' if status == 'shell' else status
        else:
            entry['status'] = 'open'
    return sessions


def process_arguments(pid):
    libc = ctypes.CDLL(None, use_errno=True)
    mib = (ctypes.c_int * 3)(1, 49, int(pid))
    length = ctypes.c_size_t()

    def read(buffer):
        if not libc.sysctl(mib, 3, buffer, ctypes.byref(length), None, 0):
            return
        code = ctypes.get_errno()
        if code == errno.EINVAL:
            # KERN_PROCARGS2 uses EINVAL for both exited processes and live lookup failures.
            status = subprocess.run(['/bin/ps', '-p', str(pid), '-o', 'stat='], capture_output=True, text=True, check=False, timeout=3)
            state = status.stdout.strip()
            if not status.stderr and ((status.returncode == 1 and not state) or (status.returncode == 0 and state.startswith('Z'))):
                code = errno.ESRCH
        raise OSError(code, 'Cannot read process arguments', pid)

    read(None)
    buffer = ctypes.create_string_buffer(length.value)
    read(buffer)
    data = buffer.raw[:length.value]
    argc = int.from_bytes(data[:4], sys.byteorder)
    start = data.index(b'\0', 4)
    while data[start] == 0:
        start += 1
    return [os.fsdecode(arg) for arg in data[start:].split(b'\0')[:argc]]


def opencode_terminals():
    query = subprocess.run(['ps', '-axo', 'pid=,args='], capture_output=True, text=True, check=True, timeout=3)
    pids = []
    for line in query.stdout.splitlines():
        pid, command = line.strip().split(maxsplit=1)
        if Path(command.split()[0]).name != 'opencode':
            continue
        try:
            args = process_arguments(pid)[1:]
        except ProcessLookupError:
            continue
        positional = []
        flags = set()
        args = iter(args)
        for arg in args:
            flag = arg.split('=', 1)[0]
            if flag.startswith('-'):
                flags.add(flag)
                if flag in ('--log-level', '--completions', '--session', '-s', '--prompt', '--server') and '=' not in arg:
                    next(args)
            else:
                positional.append(arg)
        if flags & {'--standalone', '--server', '--help', '-h', '--version', '-v', '--completions'}:
            continue
        if positional and positional[0] in ('upgrade', 'update', 'uninstall', 'acp', 'api', 'debug', 'auth', 'mcp', 'plugin', 'models', 'stats', 'run', 'session', 'service', 'reload', 'pair', 'serve'):
            continue
        pids.append(pid)
    if not pids:
        return {}
    query = subprocess.run(['lsof', '-a', '-p', ','.join(pids), '-d', 'cwd', '-Fpn'], capture_output=True, text=True, check=False, timeout=3)
    if query.returncode and query.stderr.strip():
        raise OSError('Cannot inspect OpenCode terminals: ' + query.stderr.strip())
    terminals = {}
    for line in query.stdout.splitlines():
        if line.startswith('p'):
            pid = line[1:]
        elif line.startswith('n'):
            terminals[pid] = line[1:]
    return terminals


def opencode_open_sessions(home, root):
    terminals = opencode_terminals()
    current = {}
    unobserved = set()
    snapshots = home / '.local/share/pantogram/opencode-tui'
    for pid, cwd in terminals.items():
        path = snapshots / (pid + '.json')
        try:
            with path.open() as snapshot:
                if time.time() - os.fstat(snapshot.fileno()).st_mtime > 30:
                    unobserved.add(cwd)
                    continue
                sessions = json.load(snapshot)['sessions']
        except FileNotFoundError:
            unobserved.add(cwd)
            continue
        for sid, selection in sessions.items():
            previous = current.setdefault(sid, None)
            if selection is not None and (previous is None or selection['observedAt'] > previous['observedAt']):
                current[sid] = selection
    tabs = root / 'latest/tui/tabs.json'
    if unobserved and tabs.exists():
        cli = home / '.config/opencode/cli.json'
        settings = json.loads(cli.read_text()) if cli.exists() else {}
        if settings.get('tabs', {}).get('mode') != 'off':
            data = json.loads(tabs.read_text())
            groups = [data.get('global', {})]
            groups += [group for directory, group in data.get('cwd', {}).items() if directory in unobserved]
            for group in groups:
                for tab in group.get('tabs', []):
                    current.setdefault(tab['sessionID'], None)
    return current


def opencode_sessions(home, state):
    root = home / '.local/state/opencode'
    current = {}
    active = {}
    service = root / 'service.json'
    if service.exists():
        connection = json.loads(service.read_text())
        client = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        token = base64.b64encode(('opencode:' + connection['password']).encode()).decode()
        try:
            with client.open(urllib.request.Request(connection['url'] + '/api/session/active', headers={'Authorization': 'Basic ' + token}), timeout=2) as response:
                active = json.load(response)['data']
        except urllib.error.HTTPError as error:
            error.close()
            raise RuntimeError(f'OpenCode session check failed: HTTP {error.code}') from error
        except urllib.error.URLError as error:
            refused = isinstance(error.reason, ConnectionRefusedError)
            if refused:
                if opencode_terminals():
                    raise RuntimeError('OpenCode service unavailable while terminals are open') from error
            else:
                raise RuntimeError(f'OpenCode session check failed: {error.reason}') from error
        except TimeoutError as error:
            raise RuntimeError('OpenCode session check timed out') from error
        else:
            current = opencode_open_sessions(home, root)
            for sid in active:
                current.setdefault(sid, None)
    path = home / '.local/share/opencode/opencode.db'
    if not path.exists():
        if current:
            raise SessionDatabaseError(f'{path}: database missing while sessions are active')
        return {}
    result = {}
    identities = {key.removeprefix('opencode:') for key in state.get('sessions', {}) if key.startswith('opencode:')} | current.keys()
    if not identities:
        return result
    policy_path = home / '.local/share/pantogram/routing.json'
    policy = json.loads(policy_path.read_text()) if policy_path.exists() else {}
    managed = {'auto-fallback', *policy.get('threshold-used-percent', {}), *policy.get('manual-only-prefixes', [])}
    managed.update(route['fallback'].split('/', 1)[0] for route in policy.get('models', {}).values() if 'fallback' in route)
    bindings = state.setdefault('sessions', {})
    for sid, title, directory, parent, model in session_rows(path, 'select id, title, directory, parent_id, model from session_v2 where id in (' + ','.join('?' for _ in identities) + ')', sorted(identities)):
        session = 'opencode:' + sid
        entry = {'client': 'OpenCode', 'name': title, 'cwd': directory, 'current': sid in current,
                 'status': 'busy' if sid in active else 'idle' if sid in current else 'inactive', 'agent': bool(parent)}
        selection = current.get(sid)
        if sid in current and selection is None and model is not None:
            selection = json.loads(model)
        if selection is not None:
            provider = selection['providerID']
            if provider == 'requesty':
                provider = 'requesty-api'
            entry['selected_model'] = provider + '/' + selection['id']
            if parent:
                entry['parent'] = 'opencode:' + parent
            entry['outside_proxy'] = provider not in managed
            if not entry['outside_proxy']:
                bindings.setdefault(session, {'owner': session})
        result[session] = entry
    return result


def codex_sessions(home, state, include_external):
    root = home / '.codex'
    locks = []
    for path in (root / 'thread-writer-locks').glob('*.lock'):
        if path.name.startswith('.'):
            continue
        with path.open() as stream:
            try:
                fcntl.flock(stream, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                locks.append(path.stem)
            else:
                fcntl.flock(stream, fcntl.LOCK_UN)
    if not locks:
        return {}
    config = home / '.local/share/pantogram/proxy.json'
    directory = Path(json.loads(config.read_text())['oauth']['auth-dir']).expanduser() if config.exists() else home / '.local/share/pantogram/auth'
    auth = root / 'auth.json'
    credentials = json.loads(auth.read_text()) if auth.exists() else {}
    account = credentials.get('tokens', {}).get('account_id') if credentials.get('auth_mode') != 'apikey' and not credentials.get('OPENAI_API_KEY') else None
    prefixes = set()
    if account:
        for path in directory.glob('*.json'):
            entry = json.loads(path.read_text())
            if entry.get('type') == 'codex' and not entry.get('disabled') and entry.get('account_id') == account:
                prefixes.add(entry['prefix'])
    if not prefixes and not include_external:
        return {}
    if len(prefixes) > 1:
        raise RuntimeError('Native Codex account matches multiple channels: ' + ', '.join(sorted(prefixes)))
    prefix = next(iter(prefixes), None)
    result = {}
    for sid, title, name, model, provider, source, directory in session_rows(root / 'state_5.sqlite', 'select id,title,name,model,model_provider,source,cwd from threads where id in (' + ','.join('?' for _ in locks) + ')', locks):
        shared_quota = prefix and provider == 'openai'
        if not shared_quota and not include_external:
            continue
        identity = 'codex:' + sid
        result[identity] = {'client': 'Codex', 'name': name or title, 'cwd': directory, 'current': True,
                            'status': 'open', 'agent': 'subagent' in source, 'outside_proxy': True, 'model': model or ''}
        if shared_quota:
            state.setdefault('sessions', {})[identity] = {'owner': identity, 'prefix': prefix, 'model': model or '', 'native': True}
    return result


def routed_sessions(home, state, include_external=False):
    sessions = live_sessions(home)
    for session in sessions:
        if session in state.get('sessions', {}):
            continue
        legacy = home / '.local/share/pantogram/session-routing' / (hashlib.sha256(session.encode()).hexdigest() + '.json')
        if legacy.exists():
            model = json.loads(legacy.read_text())
            state.setdefault('sessions', {})[session] = {
                'owner': session, 'prefix': model.split('/', 1)[0], 'model': model,
                'automatic': model.startswith('auto-fallback/'),
            }
    state['session_errors'] = {}
    for client, discover, args in [('OpenCode', opencode_sessions, ()), ('Codex', codex_sessions, (include_external,))]:
        try:
            sessions.update(discover(home, state, *args))
        except SessionDatabaseError as error:
            state['session_errors'][client] = str(error)
    return sessions


def session_snapshot(home, root, include_external=False):
    path = root / 'balancing.state.json'
    state = json.loads(path.read_text()) if path.exists() else {}
    live = routed_sessions(home, state, include_external)
    bindings = state.get('sessions', {})
    idle = {}
    for session, entry in live.items():
        if session not in bindings or entry.get('outside_proxy') or entry['status'] not in ('idle', 'waiting'):
            continue
        selected = entry.get('selected_model')
        if selected:
            if selected.startswith('auto-fallback/'):
                idle[session] = {'model': selected, 'parent': entry.get('parent', '')}
        elif bindings[session].get('automatic'):
            idle[session] = {}
    if idle:
        config = json.loads((root / 'proxy.json').read_text())
        server = config['server']
        request = urllib.request.Request(
            f"http://{server['host']}:{server['port']}/pantogram/session-routes",
            data=json.dumps(idle).encode(),
            headers={'Authorization': 'Bearer ' + config['access']['api-keys'][0], 'Content-Type': 'application/json'},
        )
        client = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        try:
            with client.open(request, timeout=2) as response:
                next_routes = json.load(response)
        except (urllib.error.URLError, TimeoutError) as error:
            if isinstance(error, urllib.error.HTTPError):
                error.close()
            state['route_error'] = str(error)
        else:
            for session, target in next_routes.items():
                live[session]['next_target'] = target
    return state, live


def session_route(state, session, entry):
    bindings = state['sessions']
    binding = bindings[session]
    owner = bindings.get(binding['owner'], binding)
    if target := entry.get('next_target'):
        return target.split('/', 1)[0], target
    if (selected := entry.get('selected_model')) and (entry['status'] != 'busy' or not owner.get('prefix')):
        return selected.split('/', 1)[0], selected
    return owner.get('prefix', '?'), binding.get('target_model') or binding.get('model', owner.get('model', ''))


def channel_clients(state, live, prefixes):
    clients = {}
    for session, binding in state.get('sessions', {}).items():
        entry = live.get(session)
        if entry and entry.get('outside_proxy') and not binding.get('native'):
            continue
        if entry and entry.get('current') and session_route(state, session, entry)[0] in prefixes:
            clients.setdefault(entry['client'], []).append((session, entry))
    parts = []
    for client, entries in sorted(clients.items()):
        roots = [entry for _, entry in entries if not entry.get('agent')]
        agents = len(entries) - len(roots)
        busy = sum(entry['status'] == 'busy' for entry in roots)
        activity = f' ({busy} busy)' if busy else ''
        parts.append(f'{client}: {len(roots)}' + activity + (f', {agents} agent' + ('s' if agents != 1 else '') if agents else ''))
    return '  Clients: ' + ' · '.join(parts) if parts else ''


def terminal_size(full):
    return shutil.get_terminal_size() if sys.stdout.isatty() and not full else None


def interactive_dashboard(full):
    return not full and os.getenv('TERM') not in (None, '', 'dumb') and sys.stdin.isatty() and sys.stdout.isatty()


def cell_width(value):
    return sum(0 if unicodedata.combining(char) else 2 if unicodedata.east_asian_width(char) in 'WF' else 1 for char in value)


def fit_line(value, width):
    if cell_width(value) <= width:
        return value
    end = 0
    used = 0
    for char in value:
        used += cell_width(char)
        if used >= width:
            break
        end += 1
    return value[:end].rstrip() + '…'


def quota_dashboard(blocks, state, sessions, *, include_history=False, include_external=False, size=None):
    width = max(1, size.columns - 1) if size else 116
    quotas = ['Quotas']
    headings = {0}
    for prefixes, text in blocks:
        heading, *details = text.splitlines()
        headings.add(len(quotas))
        quotas.append(heading)
        if prefixes and (clients := channel_clients(state, sessions, prefixes)):
            details.extend(clients.split(' · '))
        line = ''
        for detail in details:
            part = detail.strip()
            joined = line + '  ·  ' + part if line else '  ' + part
            if line and cell_width(joined) > width:
                quotas.append(line)
                line = '  ' + part
            else:
                line = joined
        if line:
            quotas.append(line)
    table = session_lines(state, sessions, include_history, include_external)
    headings.add(len(quotas) + 1)
    lines = quotas + table
    if size:
        limit = max(1, size.lines - 1)
        if len(lines) > limit:
            visible = max(0, limit - 1)
            header = next(i for i, row in enumerate(table) if row.startswith('SESSION '))
            first_row = len(quotas) + header + 1
            hidden = len(lines) - max(first_row, visible)
            hint = f'{hidden} more sessions · --full' if visible >= first_row and hidden else 'More details · --full'
            lines = [*lines[:visible], hint]
        lines = [fit_line(line, width) for line in lines]
    if sys.stdout.isatty() and os.getenv('TERM') not in (None, '', 'dumb') and 'NO_COLOR' not in os.environ:
        lines = [f'\033[1m{line}\033[0m' if i in headings else line for i, line in enumerate(lines)]
    return '\n'.join(lines)


def session_diagnostics(state):
    errors = state.get('session_errors', {})
    lines = [f'{client} sessions ERROR: {error}' for client, error in errors.items()]
    if state.get('route_error'):
        lines.append(f"Next route lookup failed; showing last recorded routes ({state['route_error']}).")
    return lines


def session_display_rows(state, sessions, include_history=False, include_external=False):
    errors = state.get('session_errors', {})
    bindings = state.get('sessions', {})
    candidates = dict.fromkeys((*bindings, *sessions)) if include_external else bindings
    for session in sorted(candidates, key=lambda sid: (sessions.get(sid, {}).get('status') == 'busy', bindings.get(sid, {}).get('last_seen', '')), reverse=True):
        binding = bindings.get(session)
        entry = sessions.get(session, {})
        current = entry.get('current', False)
        outside_proxy = binding is None or entry.get('outside_proxy')
        if outside_proxy and not (include_external and current):
            continue
        if not current and not include_history:
            continue
        selected = entry.get('selected_model')
        if outside_proxy:
            mode = 'direct'
            channel, model = session_route(state, session, entry) if binding and binding.get('native') else ('-', entry.get('model', ''))
        else:
            root = bindings.get(binding['owner'], binding)
            automatic = selected.startswith('auto-fallback/') if selected else root.get('automatic')
            mode = 'auto' if automatic else 'pinned'
            channel, model = session_route(state, session, entry)
        if not current:
            mode += '*'
        shown_model = (selected or model).removeprefix('auto-fallback/').removeprefix(channel + '/')
        label = ' '.join((entry.get('name') or entry.get('cwd') or 'last recorded; session closed').split())
        client = entry.get('client') or ('OpenCode' if session.startswith('opencode:') else 'Codex' if session.startswith('codex:') else 'Claude Code')
        status = ('unavailable' if client in errors else entry.get('status', 'inactive')) + ('/agent' if entry.get('agent') else '')
        yield session, client, status, mode, channel, shown_model, label


def session_lines(state, sessions, include_history=False, include_external=False):
    lines = ['', 'Sessions', *session_diagnostics(state),
             'SESSION      CLIENT      STATUS     MODE   CHANNEL        MODEL                 NAME / DIRECTORY']
    rows = list(session_display_rows(state, sessions, include_history, include_external))
    for session, client, status, mode, channel, model, label in rows:
        lines.append(f'{session.split(":")[-1][:12]:12} {client:11} {status:10} {mode:6} {channel:14} {model:21} {label}')
    if not rows:
        lines.append('No open sessions verified; client inspection failed.' if state.get('session_errors') else
                     'No routed sessions are currently open. Use pantogram-stats --all to include recorded sessions.')
    return lines


def claude_settings_path():
    return Path.home() / ".claude/settings.json"


def launch_target(root, name):
    label = plistlib.loads((root / f"{name}.plist").read_bytes())["Label"]
    return f"gui/{os.getuid()}/{label}"


def connect(root, *, required_model=None, start=True):
    config = json.loads((root / "proxy.json").read_text())
    settings = json.loads(claude_settings_path().read_text())
    server = config["server"]
    base_url = f"http://{server['host']}:{server['port']}"
    if settings["env"]["ANTHROPIC_BASE_URL"] != base_url:
        raise RuntimeError(f"{claude_settings_path()} points ANTHROPIC_BASE_URL away from the proxy at {base_url}")
    key = config["access"]["api-keys"][0]
    request = urllib.request.Request(
        base_url + "/v1/models",
        headers={"Authorization": "Bearer " + key, "Anthropic-Version": "2023-06-01"},
    )
    client = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    required = {
        value for name, value in settings["env"].items()
        if name.startswith("ANTHROPIC_DEFAULT_") and name.endswith("_MODEL")
        and not value.startswith("pantogram-helper/")
    }
    if required_model:
        required.add(required_model)

    def ready():
        try:
            with client.open(request, timeout=2) as response:
                return json.load(response)
        except urllib.error.HTTPError as error:
            raise RuntimeError(f"proxy authentication/readiness failed: HTTP {error.code}") from error
        except urllib.error.URLError as error:
            if isinstance(error.reason, ConnectionRefusedError):
                return None
            raise

    with (root / "startup.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        catalog = ready()
        if catalog is None:
            if not start:
                raise RuntimeError("the proxy is not running")
            target = launch_target(root, "proxy")
            registered = subprocess.run(
                ["launchctl", "print", target], capture_output=True, check=False
            ).returncode == 0
            if registered:
                command = ["launchctl", "kickstart", target]
            else:
                command = [
                    "launchctl", "bootstrap", f"gui/{os.getuid()}",
                    str(root / "proxy.plist"),
                ]
            print("pantogram: starting Pantogram…", file=sys.stderr)
            subprocess.run(command, check=True)
    # Outside the lock, or one launch waiting for a model nobody serves would stop all others.
    deadline = time.monotonic() + 30
    while catalog is None or required - {item["id"] for item in catalog["data"]}:
        if time.monotonic() >= deadline:
            missing = required - {item["id"] for item in catalog["data"]} if catalog else required
            raise RuntimeError("proxy models not ready within 30s: " + ", ".join(sorted(missing)))
        time.sleep(0.25)
        catalog = ready()

    models = {item["id"]: item.get("max_input_tokens") for item in catalog["data"]}
    minimum = int(settings["env"]["CLAUDE_CODE_MAX_CONTEXT_TOKENS"])
    codex_request = urllib.request.Request(
        base_url + "/v1/models?client_version=pi",
        headers={"Authorization": "Bearer " + key},
    )
    with client.open(codex_request, timeout=10) as response:
        codex_catalog = {item["slug"]: item for item in json.load(response)["models"]}
    codex_models = {name: item.get("context_window") for name, item in codex_catalog.items()}
    undersized = {}
    for name in sorted(models.keys() & codex_models.keys()):
        sizes = (models[name], codex_models[name])
        if any(not isinstance(size, int) or size < minimum for size in sizes):
            undersized[name] = sizes
    if required_short := {name: undersized[name] for name in sorted(required & undersized.keys())}:
        raise RuntimeError(f"proxy context windows below required {minimum} (Anthropic, Codex): {required_short}")
    differences = {
        name: (models.get(name), codex_models.get(name))
        for name in sorted((models.keys() | codex_models.keys()) - undersized.keys())
        if name not in models or name not in codex_models or models[name] != codex_models[name]
    }
    if differences:
        raise RuntimeError(f"Anthropic and Codex model catalogs disagree: {differences}")
    if undersized:
        # A window the configuration itself declares below the requirement is a helper-only route.
        declared = {
            f"{group['prefix']}/{model.get('alias', model['name'])}"
            for groups in config.get("api-keys", {}).values() for group in groups if "prefix" in group
            for model in group.get("models", []) if model.get("max-context-length", minimum) < minimum
        }
        if unexpected := {name: sizes for name, sizes in undersized.items() if name not in declared}:
            print(f"pantogram: models below the {minimum}-token context requirement (Anthropic, Codex): {unexpected}", file=sys.stderr)
        catalog["data"] = [model for model in catalog["data"] if model["id"] not in undersized]
    for model in catalog["data"]:
        model["supported_reasoning_levels"] = codex_catalog[model["id"]].get("supported_reasoning_levels", [])
    with (root / "startup.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        auth_target = launch_target(root, "auth")
        if subprocess.run(["launchctl", "print", auth_target], capture_output=True, check=False).returncode:
            subprocess.run(
                ["launchctl", "bootstrap", f"gui/{os.getuid()}", str(root / "auth.plist")],
                check=True,
            )

    return {"base_url": base_url, "key": key, "models": catalog["data"], "minimum": minimum}


def publish_models(root):
    """Write the live model list into the Claude settings, which running sessions reload."""
    names = sorted(item["id"] for item in connect(root, start=False)["models"])
    picker = {"replaceBuiltInOptions": True, "options": [{"model": name, "label": name} for name in names]}
    path = claude_settings_path().resolve()
    settings = json.loads(path.read_text())
    if settings.get("modelPicker") == picker:
        return
    settings["modelPicker"] = picker
    staging = path.with_name(path.name + ".pantogram-new")
    staging.write_text(json.dumps(settings, indent=2, ensure_ascii=False) + "\n")
    staging.chmod(path.stat().st_mode)
    staging.replace(path)


if __name__ == "__main__":
    try:
        if sys.argv[1:] == ["--publish-models"]:
            publish_models(Path.home() / ".local/share/pantogram")
        else:
            connection = connect(Path.home() / ".local/share/pantogram")
            print(connection["key"] if sys.argv[1:] == ["--codex-auth"] else json.dumps(connection))
    except (OSError, RuntimeError, ValueError, subprocess.SubprocessError, urllib.error.URLError) as error:
        sys.exit(f"pantogram: {error}")

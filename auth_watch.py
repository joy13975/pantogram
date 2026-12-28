#!/usr/bin/env python3
import fcntl
import hashlib
import json
import os
import subprocess
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import UTC, datetime
from pathlib import Path

LOGIN_RETRY_SECONDS = 600


def digest(values):
    return hashlib.sha256(json.dumps(values).encode()).hexdigest()


def needs_login(credential):
    message = credential['status_message'].lower()
    return message == 'unauthorized' or any(text in message for text in ('invalid grant', 'invalid_grant', 'refresh token invalid'))


def expired(auth):
    return bool(auth.get('expired')) and datetime.fromisoformat(auth['expired']) <= datetime.now(UTC)


def login_warning(auth):
    return f"EXPIRED\npantogram reauth {auth['prefix']}"


def subscriptions(root):
    result = {}
    for path in sorted((root / 'auth').glob('*.json')):
        auth = json.loads(path.read_text())
        if auth.get('type') not in ('claude', 'codex') or not auth.get('prefix'):
            continue
        if auth['prefix'] in result:
            raise RuntimeError(f'Multiple subscription credentials use {auth["prefix"]}')
        result[auth['prefix']] = (path, auth)
    return result


def chrome_profile(root, auth):
    path = root / 'auth.json'
    profiles = json.loads(path.read_text())['chrome-profiles'] if path.exists() else {}
    profile = profiles.get(auth['prefix'])
    if not profile:
        raise RuntimeError(f'No Chrome profile configured for {auth["prefix"]} in {path}')
    state = json.loads((Path.home() / 'Library/Application Support/Google/Chrome/Local State').read_text())
    if profile not in state['profile']['info_cache']:
        raise RuntimeError(f'Configured Chrome profile {profile!r} for {auth["prefix"]} does not exist')
    return profile


def prompt_login(account):
    script = """
    on run argv
        activate
        set answer to display dialog (item 1 of argv) with title "Pantogram" buttons {"Later", "Sign In"} default button "Sign In" giving up after 120
        if gave up of answer then return "Later"
        return button returned of answer
    end run
    """
    result = subprocess.run(['osascript', '-e', script, account], check=True, text=True, capture_output=True)
    return result.stdout.strip() == 'Sign In'


def check(root, channels=None, refresh=False, prompts=None, accepted=None):
    config = json.loads((root / 'proxy.json').read_text())
    server = config['server']
    base = f"http://{server['host']}:{server['port']}/v8/management"
    key = (root / 'management.key').read_text().strip()
    client = urllib.request.build_opener(urllib.request.ProxyHandler({}))

    def api_request(path, data=None):
        request = urllib.request.Request(base + path, data=json.dumps(data).encode() if data is not None else None,
                                         headers={'Authorization': 'Bearer ' + key, 'Content-Type': 'application/json'})
        with client.open(request, timeout=10) as response:
            return json.load(response)

    state_file = root / 'auth-watch.state.json'
    state = json.loads(state_file.read_text()) if state_file.exists() else {}

    def save():
        staging = root / 'auth-watch.state.new'
        with open(staging, 'w', opener=lambda path, flags: os.open(path, flags, 0o600)) as file:
            json.dump(state, file)
        staging.replace(state_file)

    credentials = {item['name']: item for item in api_request('/credentials')['files']}
    busy = set() if refresh else {entry['provider'] for entry in state.values() if entry.get('state')}
    errors = []
    selected = subscriptions(root)
    if channels is not None:
        unknown = channels - selected.keys()
        if unknown:
            raise RuntimeError('Unknown subscription channel: ' + ', '.join(sorted(unknown)))
        selected = {prefix: record for prefix, record in selected.items() if prefix in channels}
    for path, auth in selected.values():
        provider = auth.get('type')
        credential = credentials[path.name]
        if credential['disabled']:
            if refresh:
                raise RuntimeError(f'{auth["prefix"]}: subscription is disabled')
            continue
        if refresh and (needs_login(credential) or expired(auth)):
            try:
                result = api_request('/credentials/refresh', {'name': path.name})
            except urllib.error.HTTPError as error:
                message = error.read().decode()
                if not needs_login({'status_message': message}):
                    raise RuntimeError(f'{auth["prefix"]}: refresh failed (HTTP {error.code}): {message}') from error
                print(f'{auth["prefix"]}: refresh rejected; browser sign-in required', flush=True)
                state.pop(path.name, None)
            else:
                if not result.get('ok'):
                    raise RuntimeError(f'{auth["prefix"]}: SDK refresh did not succeed')
                auth = json.loads(path.read_text())
                credential = next(item for item in api_request('/credentials')['files'] if item['name'] == path.name)
                if needs_login(credential) or expired(auth):
                    raise RuntimeError(f'{auth["prefix"]}: refreshed credential remains unauthorized')
                state.pop(path.name, None)
        generation = digest([auth.get('access_token'), auth.get('refresh_token')])
        identity = digest([provider, auth.get('email'), auth.get('account_id'), auth['prefix']])
        entry = state.get(path.name)
        if entry and generation != entry['generation'] and identity == entry['identity']:
            if needs_login(credential):
                if not api_request('/credentials/refresh', {'name': path.name}).get('ok'):
                    raise RuntimeError(f'{auth["prefix"]}: renewed credential could not refresh SDK authorization')
                credential = next(item for item in api_request('/credentials')['files'] if item['name'] == path.name)
            if credential['status'] == 'active' and not credential['unavailable']:
                del state[path.name]
                busy.discard(provider)
                print(f'pantogram: {provider} credential recovered', flush=True)
                continue
        if entry and entry.get('state'):
            result = api_request('/oauth/status?' + urllib.parse.urlencode({'state': entry['state']}))
            if result['status'] == 'wait':
                continue
            if result['status'] == 'error':
                error = result['error']
            elif result['status'] == 'ok':
                if generation == entry['generation'] or identity != entry['identity']:
                    error = f'Authorization did not renew the known credential {path.name}'
                elif credential['status'] != 'active' or credential['unavailable']:
                    continue
                else:
                    del state[path.name]
                    busy.discard(provider)
                    print(f'pantogram: {provider} authorization restored', flush=True)
                    continue
            else:
                raise RuntimeError(f'Unexpected OAuth status: {result["status"]}')
            entry.pop('state')
            entry['retry_at'] = time.time() + LOGIN_RETRY_SECONDS
            busy.discard(provider)
            errors.append(f'{auth["prefix"]}: {error}')
            continue
        if not needs_login(credential) and not expired(auth):
            if credential['status'] == 'active' and not credential['unavailable']:
                state.pop(path.name, None)
            continue
        if provider in busy:
            continue
        if accepted is not None and accepted != (identity, generation):
            continue
        if not refresh and accepted is None and entry and entry['generation'] == generation and entry.get('retry_at', 0) > time.time():
            continue
        profile = chrome_profile(root, auth)
        if prompts is not None:
            prefix = auth['prefix']
            reason = 'EXPIRED' if expired(auth) else 'SIGN-IN REQUIRED'
            message = f"{prefix} · {reason}\nSign in as {auth.get('email', '')} in Chrome {profile} within five minutes of choosing Sign In."
            prompts.append((prefix, message, (identity, generation)))
            state[path.name] = {'generation': generation, 'identity': identity, 'provider': provider,
                                'retry_at': time.time() + LOGIN_RETRY_SECONDS}
            busy.add(provider)
            continue
        result = api_request('/oauth/auth-url?' + urllib.parse.urlencode({'provider': provider, 'is_webui': 'true'}))
        if result['status'] != 'ok' or not result['state'] or not result['url']:
            raise RuntimeError('Proxy did not return an OAuth authorization URL and state')
        url = result['url']
        if provider == 'claude':
            # claude.ai authorizes whichever account the profile holds unless the URL names an organization.
            url += '&' + urllib.parse.urlencode({'orgUUID': auth['organization_uuid']})
        state[path.name] = {'generation': generation, 'identity': identity, 'provider': provider, 'state': result['state']}
        save()
        try:
            subprocess.run(['open', '-na', 'Google Chrome', '--args', f'--profile-directory={profile}', '--new-window', url], check=True)
        except (OSError, subprocess.CalledProcessError):
            state[path.name].pop('state')
            state[path.name]['retry_at'] = time.time() + LOGIN_RETRY_SECONDS
            save()
            raise
        busy.add(provider)
        print(f'{auth["prefix"]}: opened Chrome {profile} for {auth.get("email", "")}; complete sign-in within five minutes', flush=True)
    save()
    if errors:
        raise RuntimeError('; '.join(errors))
    return {auth['prefix'] for path, auth in selected.values() if path.name in state}


def reauth(root, channels):
    selected = set(channels) if channels else {prefix for prefix, (_, auth) in subscriptions(root).items() if not auth.get('disabled')}
    for channel in sorted(selected):
        with (root / 'auth-watch.lock').open('a') as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            pending = check(root, {channel}, refresh=True)
        deadline = time.monotonic() + 310
        while pending:
            if time.monotonic() >= deadline:
                raise RuntimeError(f'{channel}: sign-in timed out; run pantogram reauth {channel} to retry')
            time.sleep(1)
            with (root / 'auth-watch.lock').open('a') as lock:
                fcntl.flock(lock, fcntl.LOCK_EX)
                pending = check(root, {channel})
        print(f'{channel}: authorized', flush=True)


if __name__ == '__main__':
    root = Path.home() / '.local/share/pantogram'
    with (root / 'auth-watch.lock').open('a') as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        prompts = []
        check(root, prompts=prompts)
    for prefix, message, account in prompts:
        if prompt_login(message):
            with (root / 'auth-watch.lock').open('a') as lock:
                fcntl.flock(lock, fcntl.LOCK_EX)
                check(root, {prefix}, accepted=account)

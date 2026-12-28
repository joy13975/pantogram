import curses
import os
import re
import time
from dataclasses import dataclass
from queue import Empty, SimpleQueue
from threading import Thread

from proxy_runtime import (
    cell_width,
    channel_clients,
    fit_line,
    session_diagnostics,
    session_display_rows,
)

DESKTOP_WIDTH = 87
NAME_WIDTH = 14
RESET_WIDTH = 12


@dataclass
class Row:
    lines: list[list[tuple[str, str]]]  # Each line is (text, tone) spans.
    detail: str


@dataclass
class Table:
    header: str
    rows: list[Row]
    notice: str = ''


@dataclass
class Account:
    channel: str
    usage: list[str]
    problems: list[str]
    clients: str
    detail: str


def terminal_palette():
    if 'NO_COLOR' in os.environ or not curses.has_colors():
        return {}
    colors = (
        ('account', curses.COLOR_CYAN, 81),
        ('session', curses.COLOR_MAGENTA, 183),
        ('busy', curses.COLOR_GREEN, 114),
        ('accent', curses.COLOR_YELLOW, 221),
        ('error', curses.COLOR_RED, 203),
        ('muted', curses.COLOR_WHITE, 246),
    )
    try:
        curses.use_default_colors()
        for pair, (_, basic, extended) in enumerate(colors, 1):
            curses.init_pair(pair, extended if curses.COLORS >= 256 else basic, -1)
    except curses.error:
        return {}
    return {role: curses.color_pair(pair) for pair, (role, _, _) in enumerate(colors, 1)}


def line_text(line):
    return ''.join(text for text, _ in line).rstrip()


def padded(value, width):
    cell = fit_line(''.join(c for c in value if c.isprintable()), width)
    return cell + ' ' * (width - cell_width(cell))


def columns(values, widths, tones):
    line = []
    for value, width, tone in zip(values, widths, tones, strict=True):
        line += [('  ', ''), (padded(value, width), tone)]
    return line[1:]


def parse_account(prefixes, text, state, sessions):
    heading, *details = text.splitlines()
    channel, _, inline = heading.partition('  ·  ')
    clients = channel_clients(state, sessions, prefixes).strip().removeprefix('Clients: ') or '—'
    parts = [part.strip() for part in details]
    problems = [part for part in parts if part.startswith(('EXPIRED', 'Quota check failed:', 'ERROR:'))]
    usage = [part for part in (inline, *parts) if part and part not in problems
             and not part.startswith(('Quota updated:', 'Failed check:', 'Switch at'))]
    return Account(channel, usage, problems, clients, '\n'.join([heading, *parts, f'Clients: {clients}']))


def subscription_window(text):
    match = re.match(r'^(.+?): ([\d.]+)% used \((?:resets (.+?) \S+|reset time not reported)\)$', text)
    return match and (match[1], float(match[2]), match[3] or '—')


def meter(text):
    """Read one quota line as its label, percent used, and reset time or money left."""
    if window := subscription_window(text):
        return window
    if match := re.match(r'^Month: \$(-?)([\d.]+) left of \$([\d.]+) \(([\d.]+)% used\)$', text):
        return 'mo', float(match[4]), f'{match[1]}${float(match[2]):.0f} left of ${float(match[3]):.0f}'
    if match := re.match(r'^\$([\d.]+) of \$([\d.]+) used today', text):
        used, limit = float(match[1]), float(match[2])
        return 'day', used / limit * 100, f'${limit - used:.0f} left of ${limit:.0f}'
    return None


def desktop_accounts(accounts, width):
    usage_width = min(68, width - 16 - max(10, width // 4) - 4)
    widths = (16, usage_width, width - 16 - usage_width - 4)
    rows = []
    for account in accounts:
        errors = [problem for problem in account.problems if problem.startswith('ERROR:')]
        usage = '  |  '.join(f'{window[0]} {window[1]:.1f}% · {window[2]}' if (window := subscription_window(part)) else part
                             for part in (*account.usage, *errors))
        value = ('! ' if account.problems else '') + usage
        if 'EXPIRED' in account.problems:
            value = 'EXPIRED · Sign in'
        line = columns((account.channel, value, account.clients), widths, ('account', 'error' if account.problems else '', ''))
        rows.append(Row([line], account.detail))
    return Table(line_text(columns(('Account', 'Usage / reset', 'Clients'), widths, ('', '', ''))), rows)


def narrow_accounts(accounts, width):
    """Give each quota window its own line, so percentages and resets are never cut off."""
    meters = [found for account in accounts for part in account.usage if (found := meter(part))]
    fixed = NAME_WIDTH + 2 + 1 + 4
    label_width = min(max((cell_width(label) for label, _, _ in meters), default=0), width - fixed)
    spare = width - fixed - label_width
    note_width = max((cell_width(note) for _, _, note in meters), default=0)
    note_width = max(note_width, RESET_WIDTH) if spare >= note_width + 2 else RESET_WIDTH
    if spare < note_width + 2:
        note_width = 0
    else:
        spare -= note_width + 2
    client_width = spare - 15 if spare >= 27 else 0
    gauge_width = 12 if client_width else min(20, spare - 1) if spare > 5 else 0
    text_width = width - NAME_WIDTH - 2 - (client_width + 2 if client_width else 0)

    rows = []
    for account in accounts:
        lines = []
        for part in account.usage:
            if part.startswith('Weekday pace') or 'EXPIRED' in account.problems:
                continue
            found = meter(part)
            if not found:
                text = 'Balance unknown' if part == 'API balance unavailable' else part
                lines.append([(padded(text, text_width), 'muted')])
                continue
            label, percent, note = found
            level = 'error' if percent >= 90 else 'accent' if percent >= 75 else ''
            line = [(padded(label, label_width), 'muted'), (' ', '')]
            if gauge_width:
                filled = round(percent / 100 * gauge_width)
                filled = max(int(percent > 0), min(gauge_width - int(percent < 100), filled))
                line += [('━' * filled, level or 'busy'), ('─' * (gauge_width - filled), 'muted'), (' ', '')]
            line.append((f'{int(percent)}%'.rjust(4), level))
            if note_width:
                note = note if cell_width(note) <= note_width else note.split(' of ')[0]
                line += [('  ', ''), (padded(note, note_width), '')]
            lines.append(line)
        for problem in account.problems:
            text = '! ' + problem
            if problem == 'EXPIRED':
                text = 'EXPIRED' if width < NAME_WIDTH + 19 else 'EXPIRED · Sign in'
            lines.append([(padded(text, text_width), 'error')])
        if client_width and lines:
            lines[0] += [('  ', ''), (padded(account.clients, client_width), '')]
        rows.append(Row([[(padded('' if i else account.channel, NAME_WIDTH), 'account'), ('  ', ''), *line]
                         for i, line in enumerate(lines or [[]])], account.detail))
    used = padded('Used', (gauge_width + 1 if gauge_width else 0) + 4)
    header = f"{padded('Account', NAME_WIDTH)}  {' ' * label_width} {used}"
    if note_width:
        header += '  ' + padded('Reset / left', note_width)
    if client_width:
        header += '  Clients'
    return Table(header.rstrip(), rows)


def tables(blocks, state, sessions, *, width, include_history=False, include_external=False):
    wide = width >= DESKTOP_WIDTH
    accounts = [parse_account(prefixes, text, state, sessions) for prefixes, text in blocks]
    quota_table = (desktop_accounts if wide else narrow_accounts)(accounts, width)

    session_widths = (min(55, width - 69), 11, 10, 14, 18, 6) if wide else (width - 27, 14, 9)
    labels = ('Title', 'Client', 'State', 'Channel', 'Model', 'Mode') if wide else ('Title', 'Channel', 'State')
    if width < 60:
        session_widths = (width - 22, 13, 5) if width < 38 else (width - 25, 14, 7)
    rows = []
    for sid, client, status, mode, channel, model, title in session_display_rows(state, sessions, include_history, include_external):
        values = (title, client, status, channel, model, mode) if wide else (title, channel, status)
        details = f'{title}\nSession: {sid}\nClient: {client} · {status}\nChannel: {channel}\nModel: {model}\nMode: {mode}'
        state_tone = {'idle': 'muted', 'busy': 'busy', 'waiting': 'accent', 'unavailable': 'error'}.get(status.split('/', 1)[0], '')
        tones = ('', '', state_tone, 'account', '', '') if wide else ('', 'account', state_tone)
        rows.append(Row([columns(values, session_widths, tones)], details))
    header = line_text(columns(labels, session_widths, [''] * len(labels)))
    return quota_table, Table(header, rows, '\n'.join(session_diagnostics(state)))


def visible_rows(rows, selected, count):
    """Return the range of whole rows that fits in count lines and holds the selection."""
    if not rows:
        return 0, 0
    start, end = selected, selected + 1
    used = len(rows[selected].lines)
    while start and used + len(rows[start - 1].lines) <= count:
        start -= 1
        used += len(rows[start].lines)
    while end < len(rows) and used + len(rows[end].lines) <= count:
        used += len(rows[end].lines)
        end += 1
    return start, end


def wrapped(text, width):
    for line in text.splitlines():
        line = ''.join(c for c in line if c.isprintable())
        while cell_width(line) > width:
            cut = fit_line(line, width).removesuffix('…')
            yield cut
            line = line[len(cut):].lstrip()
        yield line


def run_dashboard(load, *, interval=0, include_history=False, include_external=False):
    def ui(screen):
        palette = terminal_palette()
        try:
            curses.curs_set(0)
        except curses.error:
            pass  # Some terminals do not support cursor visibility changes.
        screen.timeout(150)
        inbox = SimpleQueue()
        pending = False
        failed = False
        error = ''
        snapshot = ([], {}, {})
        active = 0
        selected = [0, 0]
        detail = None
        offset = 0
        next_refresh = time.monotonic()

        def refresh(force=False):
            nonlocal pending
            if pending:
                return
            pending = True

            def fetch():
                try:
                    inbox.put(load(force))
                except Exception as exc:  # noqa: BLE001 - Forward worker failures to the UI.
                    inbox.put(exc)

            Thread(target=fetch, daemon=True).start()

        def write(y, value, attr=0):
            if 0 <= y < height and width > 0:
                screen.addstr(y, 0, fit_line(value, width), attr)

        while True:
            try:
                result = inbox.get_nowait()
            except Empty:
                pass
            else:
                pending = False
                next_refresh = time.monotonic() + interval if interval else float('inf')
                if isinstance(result, Exception):
                    failed, error = True, str(result)
                else:
                    blocks, state, sessions, failed = result
                    snapshot = blocks, state, sessions
                    error = ''
            if time.monotonic() >= next_refresh:
                refresh()
            height, cols = screen.getmaxyx()
            width = cols - 1
            screen.erase()

            page = 1
            table = None
            notices = ''
            if height < 11 or cols < 30:
                write(0, 'Resize to view tables · q quit')
            elif detail is not None:
                write(0, 'Details', curses.A_BOLD | palette.get('account' if active == 0 else 'session', 0))
                for i, line in enumerate(list(wrapped(detail, width))[offset:offset + height - 3], 1):
                    write(i, line)
                write(height - 1, '↑↓ scroll  Esc back  q quit' if width < 36 else '↑↓ scroll   Esc/Enter back   q quit')
            else:
                quota, sessions = tables(*snapshot, width=width - 2, include_history=include_history, include_external=include_external)
                notices = '\n'.join(filter(None, (error, sessions.notice)))
                room = height - (9 if notices else 8)
                account_lines = min(max(1, sum(len(row.lines) for row in quota.rows)), max((room + 1) // 2, room - 7))
                limits = (account_lines, room - account_lines)
                table = (quota, sessions)[active]
                write(0, 'Pantogram · refreshing…' if pending else 'Pantogram', curses.A_BOLD)
                y = 1
                sections = ('Accounts · quota sources', 'Sessions · quota consumers')
                if cols < 63:
                    sections = ('Accounts', 'Sessions')
                for i, (title, grid, count) in enumerate(zip(sections, (quota, sessions), limits, strict=True)):
                    if i:
                        write(y + 1, '─' * width)
                        y += 2
                    selected[i] = min(selected[i], max(0, len(grid.rows) - 1))
                    start, end = visible_rows(grid.rows, selected[i], count)
                    if active == i:
                        page = max(1, end - start)
                    label = f'{title}  {start + 1}–{end} of {len(grid.rows)}' if end else title
                    section_tone = 'account' if i == 0 else 'session'
                    write(y, ('› ' if active == i else '  ') + label, curses.A_BOLD | palette.get(section_tone, 0))
                    write(y + 1, '  ' + grid.header, palette.get('muted', curses.A_DIM))
                    drawn = [(j, k, line) for j in range(start, end) for k, line in enumerate(grid.rows[j].lines)]
                    for row_y, (j, k, line) in enumerate(drawn[:count], y + 2):
                        focused = active == i and j == selected[i]
                        marker = focused and k == 0
                        weight = curses.A_BOLD if focused else 0
                        write(row_y, ('› ' if marker else '  ') + line_text(line), weight)
                        if palette:
                            if marker:
                                screen.chgat(row_y, 0, 1, weight | palette['accent'])
                            x = 2
                            for span, tone in line:
                                if span and tone:
                                    screen.chgat(row_y, x, cell_width(span), weight | palette[tone])
                                x += cell_width(span)
                    if not end:
                        write(y + 2, 'Waiting for snapshot…' if pending else 'No rows')
                    y += count + 2
                if notices:
                    write(height - 2, notices.splitlines()[0], curses.A_BOLD | palette.get('error', 0))
                keys = 'q quit   Tab table   ↑↓ move   Enter details   r refresh'
                if cols < 63:
                    keys = ('q quit Tab ↑↓ Enter r' if cols < 50 else 'q quit  Tab table  ↑↓ move  Enter view  r reload') + (' e err' if notices else '')
                else:
                    keys += '   e errors' if notices else ''
                    paging = '   PgUp/PgDn page'
                    keys += paging if cell_width(keys + paging) <= width else ''
                write(height - 1, keys)
            screen.refresh()
            key = screen.getch()
            if key in (ord('q'), ord('Q')):
                return int(failed)
            if key == ord('r'):
                refresh(force=True)
            if detail is not None:
                if key in (27, 10, 13, curses.KEY_ENTER):
                    detail = None
                elif key in (curses.KEY_UP, curses.KEY_DOWN):
                    offset = max(0, min(offset + (1 if key == curses.KEY_DOWN else -1),
                                        len(list(wrapped(detail, max(3, width)))) - max(1, height - 3)))
            elif table is not None:
                if key in (9, curses.KEY_BTAB):
                    active = 1 - active
                elif key in (curses.KEY_UP, curses.KEY_DOWN, curses.KEY_PPAGE, curses.KEY_NPAGE):
                    step = {curses.KEY_UP: -1, curses.KEY_DOWN: 1, curses.KEY_PPAGE: -page, curses.KEY_NPAGE: page}[key]
                    selected[active] = max(0, min(selected[active] + step, len(table.rows) - 1))
                elif key in (10, 13, curses.KEY_ENTER) and table.rows:
                    detail = table.rows[selected[active]].detail
                    offset = 0
                elif key == ord('e') and notices:
                    detail, offset = notices, 0

    return curses.wrapper(ui)

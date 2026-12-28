import curses
import unittest
from unittest.mock import patch

from proxy_runtime import cell_width
from quota_tui import line_text, run_dashboard, tables

PALETTE = {'account': 1, 'session': 2, 'accent': 4, 'busy': 8, 'error': 16, 'muted': 32}
BLOCKS = [
    (['claude-sub-a'], 'claude-sub-a\n5h: 54.0% used (resets Dec 28 19:40 JST)\n7d: 97.0% used (resets Dec 31 22:00 JST)'),
    (['claude-sub-b'], 'claude-sub-b\n7d: 19.0% used (resets Dec 29 07:00 JST)\n  Quota check failed: quota endpoint HTTP 429'),
    (['requesty-api'], 'requesty-api\n  Month: $1200.00 left of $5000.00 (76.0% used)\n  Weekday pace (UTC): 85.0% by today; 100.0% by Friday'),
    (['claude-aws'], 'claude-aws  ·  $3.40 of $100.00 used today (Asia/Tokyo)'),
    (['claude-reserve'], 'claude-reserve  ·  API balance unavailable'),
]


def rendered(row):
    return [line_text(line) for line in row.lines]


def tones(row):
    return {text.strip(): tone for line in row.lines for text, tone in line if text.strip()}


def dashboard(blocks, state, sessions, *, rows, cols, keys):
    """Run the real dashboard loop on a recording screen; return its frames and styles."""
    frames = []
    styles = []
    keys = iter((-1, *keys, ord('q')))

    class Screen:
        def timeout(self, _):
            pass

        def getmaxyx(self):
            return rows, cols

        def erase(self):
            frames.append([''] * rows)
            styles.append({})

        def addstr(self, y, _x, text, _style=0):
            frames[-1][y] = text

        def chgat(self, y, x, _span, style):
            styles[-1][y, x] = style

        def refresh(self):
            pass

        def getch(self):
            return next(keys)

    class InlineThread:
        def __init__(self, *, target, daemon):
            self.target = target

        def start(self):
            self.target()

    with patch('quota_tui.curses.wrapper', lambda ui: ui(Screen())), patch('quota_tui.curses.curs_set'), patch('quota_tui.Thread', InlineThread), patch('quota_tui.terminal_palette', return_value=PALETTE):
        run_dashboard(lambda _: (blocks, state, sessions, False))
    return frames, styles


class QuotaTUI(unittest.TestCase):
    def test_phone_shows_every_window_and_balance_whole(self):
        accounts, _ = tables(BLOCKS, {}, {}, width=66)
        primary, secondary, requesty, bedrock, reserve = accounts.rows
        five_hour, seven_day = rendered(primary)
        self.assertRegex(five_hour, r'^claude-sub-a +5h +━+─+ +54%  Dec 28 19:40$')
        self.assertRegex(seven_day, r'^ +7d +━+─ +97%  Dec 31 22:00$')
        self.assertRegex(rendered(requesty)[0], r'mo +━+─+ +76%  \$1200 left of \$5000$')
        self.assertRegex(rendered(bedrock)[0], r'day +━─+ +3%  \$97 left of \$100$')
        self.assertIn('Balance unknown', rendered(reserve)[0])
        self.assertIn('! Quota check failed: quota endpoint HTTP 429', rendered(secondary)[1])
        self.assertNotIn('…', ''.join(line for row in accounts.rows for line in rendered(row)))
        self.assertEqual(tones(primary)['97%'], 'error')
        self.assertEqual(tones(requesty)['76%'], 'accent')
        self.assertEqual(tones(secondary)['19%'], '')

    def test_enter_opens_the_selected_account_and_returns_to_the_same_row(self):
        frames, _ = dashboard(BLOCKS, {}, {}, rows=24, cols=69, keys=[curses.KEY_DOWN, curses.KEY_DOWN, 10, 10])
        detail, back = '\n'.join(frames[-2]), frames[-1]
        self.assertIn('$1200.00 left of $5000.00', detail)
        self.assertIn('85.0% by today', detail)
        self.assertNotIn('claude-sub-a', detail)
        self.assertTrue(any(line.startswith('› requesty-api') for line in back))

    def test_every_width_keeps_the_percentages_inside_the_terminal(self):
        state = {'sessions': {'s': {'owner': 's', 'prefix': 'claude-sub-a', 'model': 'claude-sub-a/claude-opus-5-6'}}}
        live = {'s': {'name': '日本語の調査', 'client': 'Claude Code', 'status': 'busy/agent', 'current': True}}
        blocks = [*BLOCKS, (['claude-c'], 'claude-c\n7d oauth apps: 12.0% used (reset time not reported)')]
        for width in range(27, 160):
            with self.subTest(width=width):
                accounts, sessions = tables(blocks, state, live, width=width)
                for table in (accounts, sessions):
                    for line in (table.header, *(line for row in table.rows for line in rendered(row))):
                        self.assertLessEqual(cell_width(line), width)
                usage = '\n'.join(rendered(accounts.rows[0]))
                self.assertIn('54', usage)
                self.assertIn('97', usage)

    def test_desktop_keeps_one_line_per_account_with_clients(self):
        state = {'sessions': {'s': {'owner': 's', 'prefix': 'claude-sub-a', 'model': 'claude-sub-a/claude-opus-5-6'}}}
        live = {'s': {'name': 'Review drafts', 'client': 'Claude Code', 'status': 'idle', 'current': True}}
        accounts, _ = tables(BLOCKS, state, live, width=155)
        self.assertEqual([line for row in accounts.rows for line in rendered(row)], [
            'claude-sub-a      5h 54.0% · Dec 28 19:40  |  7d 97.0% · Dec 31 22:00                   Claude Code: 1',
            'claude-sub-b      ! 7d 19.0% · Dec 29 07:00                                             —',
            'requesty-api      Month: $1200.00 left of $5000.00 (76.0% used)  |  Weekday pace (UTC…  —',
            'claude-aws        $3.40 of $100.00 used today (Asia/Tokyo)                              —',
            'claude-reserve    API balance unavailable                                               —',
        ])

    def test_phone_scrolls_whole_accounts_and_keeps_the_footer_readable(self):
        frames, _ = dashboard(BLOCKS, {}, {}, rows=14, cols=69, keys=[curses.KEY_DOWN])
        first, second = frames[-2:]
        self.assertTrue(any(line.startswith('› claude-sub-a') for line in first))
        self.assertTrue(any('97%' in line for line in first))
        selected = next(i for i, line in enumerate(second) if line.startswith('› claude-sub-b'))
        self.assertIn('HTTP 429', second[selected + 1])
        self.assertIn('2–3 of 5', '\n'.join(second))
        for frame in (first, second):
            self.assertIn('r refresh', frame[-1])
            self.assertNotIn('…', frame[-1])

    def test_phone_rows_show_expiry_and_both_usage_windows(self):
        blocks = [
            (['claude-sub-b'], 'claude-sub-b\nEXPIRED\npantogram reauth claude-sub-b'),
            (['claude-sub-a'], 'claude-sub-a\n5h: 100.0% used (reset time not reported)\n7d: 26.0% used (reset time not reported)'),
        ]
        for cols in (30, 55, 58):
            quotas, sessions = tables(blocks, {}, {}, width=cols - 3)
            expired, usage = quotas.rows
            self.assertIn('EXPIRED', rendered(expired)[0])
            self.assertIn('error', tones(expired).values())
            self.assertIn('100%', rendered(usage)[0])
            self.assertIn('26%', rendered(usage)[1])
            for table in (quotas, sessions):
                self.assertLessEqual(cell_width(table.header), cols - 3)

    def test_narrow_tables_keep_quota_and_session_identity(self):
        state = {
            'sessions': {'busy': {'owner': 'busy', 'prefix': 'openai-sub', 'model': 'openai-sub/gpt-6.1-sol'}},
            'session_errors': {'Codex': 'database is locked'},
        }
        sessions = {'busy': {'name': '日本語の調査', 'current': True, 'status': 'busy', 'client': 'Claude Code'}}
        blocks = [(['openai-sub'], 'openai-sub\n7d: 44.0% used (resets Nov 17 11:50 JST)')]
        quotas, session_table = tables(blocks, state, sessions, width=64)
        self.assertIn('Account', quotas.header)
        self.assertIn('Used', quotas.header)
        usage, = rendered(quotas.rows[0])
        self.assertIn('openai-sub', usage)
        self.assertIn('44%', usage)
        self.assertIn('Nov 17 11:50', usage)
        self.assertIn('Claude Code: 1 (1 busy)', quotas.rows[0].detail)
        self.assertIn('日本語の調査', rendered(session_table.rows[0])[0])
        self.assertIn('gpt-6.1-sol', session_table.rows[0].detail)
        self.assertEqual(session_table.notice, 'Codex sessions ERROR: database is locked')

    def test_screen_separates_accounts_from_sessions_and_shows_focus(self):
        state = {'sessions': {'s': {'owner': 's', 'prefix': 'openai-sub', 'model': 'openai-sub/gpt-6.1-sol'}}}
        sessions = {'s': {'name': 'Review drafts', 'client': 'Codex', 'status': 'busy', 'current': True}}
        blocks = [(['openai-sub'], 'openai-sub\n7d: 44.0% used (resets Nov 17 11:50 JST)')]
        frames, styles = dashboard(blocks, state, sessions, rows=16, cols=64, keys=[9])

        initial, switched = frames[-2:]
        account = next(i for i, line in enumerate(initial) if 'openai-sub' in line)
        session = next(i for i, line in enumerate(initial) if 'Review drafts' in line)
        self.assertTrue(initial[account].startswith('› '))
        self.assertTrue(switched[session].startswith('› '))
        self.assertIn('quota sources', '\n'.join(initial[:account]))
        self.assertIn('quota consumers', '\n'.join(initial[account + 1:session]))
        self.assertIn('', initial[account + 1:session])
        self.assertIn('─' * 63, initial[account + 1:session])
        self.assertIn('q quit', initial[-1])
        self.assertTrue(styles[-2][account, 0] & PALETTE['accent'])
        self.assertTrue(styles[-1][session, 0] & PALETTE['accent'])
        self.assertTrue(any(y == session and style & PALETTE['busy'] for (y, _), style in styles[-1].items()))

    def test_quota_failure_and_busy_session_color_only_the_relevant_cells(self):
        state = {'sessions': {'s': {'owner': 's', 'prefix': 'openai-sub', 'model': 'openai-sub/gpt-6.1-sol'}}}
        live = {'s': {'name': 'Review drafts', 'client': 'Codex', 'status': 'busy/agent', 'current': True}}
        blocks = [(['openai-sub'], 'openai-sub\n7d: 44.0% used (reset time not reported)\nQuota check failed: HTTP 503')]
        accounts, sessions = tables(blocks, state, live, width=110)
        account = tones(accounts.rows[0])
        self.assertEqual((account['openai-sub'], account['! 7d 44.0% · —'], account['Codex: 1']), ('account', 'error', ''))
        session = tones(sessions.rows[0])
        self.assertEqual((session['Review drafts'], session['busy/agent']), ('', 'busy'))

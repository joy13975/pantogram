"""Requesty month-to-date spend against its budget, paced evenly over the month's UTC weekdays."""
import calendar
import json
import urllib.error
import urllib.request
from datetime import timedelta

URL = 'https://api-v2.requesty.ai/v1/manage/apikey/self'
BUDGET_GROUP_BY = 'group_label.budget_usd'


class BudgetError(Exception):
    pass


def get_json(url, key):
    request = urllib.request.Request(url, headers={'Authorization': f'Bearer {key}'})
    try:
        with urllib.request.urlopen(request, timeout=5) as response:
            return json.load(response)
    except urllib.error.HTTPError as error:
        raise BudgetError(f'http{error.code}') from error
    except OSError as error:
        raise BudgetError('net') from error
    except ValueError as error:
        raise BudgetError('parse') from error


def fetch(key, now):
    stamp = '%Y-%m-%dT%H:%M:%SZ'
    start = now.replace(day=1, hour=0, minute=0, second=0, microsecond=0)
    me = get_json(URL, key)
    # The API's default `end` is 24 hours after `start`.
    usage = get_json(f'{URL}/usage?start={start.strftime(stamp)}&end={now.strftime(stamp)}&resolution=day&group_by={BUDGET_GROUP_BY}', key)
    try:
        # A member key cannot read its group, so a group's budget is read from the usage label `requesty apply` sets.
        labels = [
            (day, row['group_by_values'][BUDGET_GROUP_BY])
            for day, entry in usage['usage'].items()
            for row in entry.get('grouped_data', [])
            if row['group_by_values'][BUDGET_GROUP_BY] != 'Unknown'
        ]
        return {
            'budget': float(me['monthly_limit']) or (float(max(labels)[1]) if labels else 0.0),
            'grouped': bool(me.get('group')),
            'spend': float(me['monthly_spend']),
        }
    except (KeyError, TypeError, ValueError, AttributeError) as error:
        raise BudgetError('parse') from error


def used_share(data):
    """Spend over budget, or None for an unlimited key."""
    if data['budget']:
        return data['spend'] / data['budget']
    if not data['grouped']:
        return None
    # A month with no request has no usage row, hence no label.
    if data['spend']:
        raise BudgetError('budget-unset')
    return 0.0


def pace(today):
    """The share of the month's weekdays gone by the end of today, and by this Sunday-to-Saturday week's Friday."""
    first = today.replace(day=1)
    last = today.replace(day=calendar.monthrange(today.year, today.month)[1])
    friday = today + timedelta(4 - today.weekday() if today.weekday() < 6 else 5)

    def weekdays(until):
        return sum((first + timedelta(n)).weekday() < 5 for n in range((min(until, last) - first).days + 1))

    return weekdays(today) / weekdays(last), weekdays(friday) / weekdays(last)

#!/usr/bin/env python3
"""Wait for the provider's live reload to apply one churn change.

usage: check-churn-reload.py LOG START added|removed|final PROXY [ADD_START]

LOG is the provider log, START the byte offset taken just before the proxy
change and PROXY the churn proxy as host:port. The check polls the log until
the reload watcher reports the change, or fails at the deadline.

An add must log `reload complete: added N` with N >= 1.

A removal must log `removed N` with N >= 1, with one exception. A slot whose
worker fails (for example, the public proxy stops answering) withdraws itself
from the running set, so the operator's removal then has nothing to stop and
the watcher truthfully logs `removed 0`. ADD_START is the offset taken before
the matching add: the removal also passes when the watcher applied the change
and the churn slot is logged as stopped between that add and START. That case prints a
warning, as it did not exercise a live removal.

A churn proxy slot refused with client_limit fails the check at once. The
log is scanned again after a passing verdict, and `final` only runs that scan
over everything logged since START, so the soak can check the whole run once
the last window is done.

CHURN_RELOAD_TIMEOUT and CHURN_RELOAD_INTERVAL (seconds) tune the poll.
"""
import os
import re
import sys
import time

COMPLETE = re.compile(r'reload complete: [^\n]*')
REFUSED = 'client registration requires recovery: client_limit'


def read_from(path, offset, end=None):
    with open(path, 'rb') as f:
        f.seek(offset)
        data = f.read() if end is None else f.read(max(0, end - offset))
        return data.decode(errors='replace')


def verdict(path, start, expected, proxy, add_start):
    """Return (passed, message) for the log as it is now."""
    text = read_from(path, start)
    counted = re.compile(r'reload complete: [^\n]*\b' + expected + r' ([1-9][0-9]*)')
    match = counted.search(text)
    if match:
        return True, 'live reload ' + expected + ': ' + match.group(0)
    if expected != 'removed' or add_start is None:
        return False, None
    complete = COMPLETE.search(text)
    if not complete:
        return False, None
    stopped = re.compile(r'reloaded slot ' + re.escape(proxy) + r' \(provider [0-9]+\) stopped:[^\n]*')
    # Only a stop between the add and the removal excuses `removed 0`. A stop
    # logged after START happened after the operator's removal, so it cannot
    # be why that removal found nothing to stop.
    died = stopped.search(read_from(path, add_start, start))
    if died:
        return True, ('::warning::churn slot had already stopped before its removal, so the reload '
                      'had nothing to remove (' + died.group(0).strip() + '; ' + complete.group(0) + ')')
    return False, None


def refused(path, offset, proxy):
    """True when the account refused the churn slot (client_limit). The proxy
    must start at a boundary, so 145.74.31.40:4052 is not 45.74.31.40:4052."""
    pattern = r'(?<![\w.:-])' + re.escape(proxy) + r' [^\n]*' + re.escape(REFUSED)
    return re.search(pattern, read_from(path, offset)) is not None


REFUSED_MESSAGE = 'The account refused a client for the churn proxy (client_limit). This run proves nothing.'


def diagnostics(path, offset):
    lines = [line for line in read_from(path, offset).splitlines() if '[proxy]' in line]
    return '\n'.join(lines[-40:])


def main(argv):
    if len(argv) not in (5, 6) or argv[3] not in ('added', 'removed', 'final'):
        sys.exit(__doc__.strip().splitlines()[2])
    path, start, expected, proxy = argv[1], int(argv[2]), argv[3], argv[4]
    add_start = int(argv[5]) if len(argv) == 6 else None
    if expected == 'final':
        if refused(path, start, proxy):
            sys.exit(REFUSED_MESSAGE)
        print('no client_limit refusal for the churn slot')
        return 0
    timeout = float(os.environ.get('CHURN_RELOAD_TIMEOUT', '60'))
    interval = float(os.environ.get('CHURN_RELOAD_INTERVAL', '2'))
    deadline = time.monotonic() + timeout
    since = start if add_start is None else min(start, add_start)
    while True:
        # A slot the account refused never ran, so its add and removal
        # exercise nothing and the resource bounds after them prove nothing.
        if refused(path, since, proxy):
            sys.exit(REFUSED_MESSAGE)
        passed, message = verdict(path, start, expected, proxy, add_start)
        if passed:
            # A refusal logged while the verdict was read still voids the run.
            if refused(path, since, proxy):
                sys.exit(REFUSED_MESSAGE)
            print(message)
            return 0
        if time.monotonic() >= deadline:
            break
        time.sleep(interval)
    print('provider [proxy] lines since the change:\n' + diagnostics(path, since), file=sys.stderr)
    sys.exit('No live reload ' + expected + ' a slot within ' + str(int(timeout)) + 's')


if __name__ == '__main__':
    sys.exit(main(sys.argv))

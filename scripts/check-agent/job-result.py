#!/usr/bin/env python3
"""Persist a oneshot service result from ExecStopPost; never run the job."""
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import time

FINISHED = '39f53479d3a045ac8e11786248231fbf'
FAILED = 'be02cf6855d2428ba40df7e9d022f03d'


def result_record(unit, previous, success, finished):
    if previous and previous.get('unit') != unit:
        raise ValueError('receipt unit mismatch')
    return {'unit': unit, 'success': success, 'finished': finished,
            'last_success': finished if success else (previous or {}).get('last_success')}


def seed_record(unit, rows):
    record = None
    for row in sorted(rows, key=lambda r: int(r.get('__REALTIME_TIMESTAMP', 0))):
        if row.get('UNIT') != unit or row.get('_PID') != '1' or row.get('MESSAGE_ID') not in (FINISHED, FAILED):
            continue
        record = result_record(unit, record, row['MESSAGE_ID'] == FINISHED,
                               int(row['__REALTIME_TIMESTAMP']) / 1e6)
    if record is None:
        raise ValueError('no verified completion events; wait for the next scheduled run')
    return record


def write_record(path, record, exclusive=False):
    # The operator pre-creates the directory and grants access in the job sandbox.
    with tempfile.NamedTemporaryFile(mode='w', dir=path.parent, prefix=path.name+'.', delete=False) as stream:
        temporary = Path(stream.name)
        try:
            json.dump(record, stream)
            stream.write('\n')
            stream.flush()
            os.fsync(stream.fileno())
            if exclusive:
                # A scheduled job may finish while migration is reading journals.
                # Never replace its newer receipt with the bootstrap record.
                os.link(temporary, path)
            else:
                os.replace(temporary, path)
            directory = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
            try:
                os.fsync(directory)
            finally:
                os.close(directory)
        finally:
            temporary.unlink(missing_ok=True)


def main():
    unit, name = sys.argv[1:3]
    path = Path(name)
    if not re.fullmatch(r'[A-Za-z0-9_.@:-]+\.service', unit) or not path.is_absolute():
        raise ValueError('unit and absolute receipt path required')
    seed = '--seed' in sys.argv[3:]
    if seed:
        if path.exists():
            raise ValueError('refusing to overwrite existing receipt while seeding')
        output = subprocess.check_output(['journalctl', 'UNIT='+unit, 'MESSAGE_ID='+FINISHED,
                                          'MESSAGE_ID='+FAILED, '--since=-40days', '-n', '100',
                                          '--no-pager', '-o', 'json'], timeout=30)
        record = seed_record(unit, [json.loads(line) for line in output.splitlines()])
    else:
        result = os.environ.get('SERVICE_RESULT')
        if not result:
            raise ValueError('SERVICE_RESULT must be supplied by systemd ExecStopPost')
        previous = json.loads(path.read_text()) if path.exists() else None
        record = result_record(unit, previous, result == 'success', time.time())
    write_record(path, record, exclusive=seed)


if __name__ == '__main__':
    try:
        main()
    except Exception:
        print('scheduled-job evidence update failed', file=sys.stderr)
        sys.exit(1)

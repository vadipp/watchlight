import importlib.util
import json
from pathlib import Path
import tempfile
import time
import unittest
from unittest.mock import patch


def load(name, filename):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(filename))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


agent = load('agent', 'agent.py')
writer = load('writer', 'job-result.py')


class JobEvidenceTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.path = Path(self.temp.name) / 'job.json'
        self.config = {'kind': 'systemd', 'unit': 'example-job.service', 'path': str(self.path), 'max_age': 100}
        self.success = writer.result_record(self.config['unit'], None, True, time.time()-10)
        writer.write_record(self.path, self.success)

    def probe(self, state='inactive', result='success', load='loaded'):
        output = f'LoadState={load}\nActiveState={state}\nResult={result}\n'.encode()
        with patch.object(agent, 'command', return_value=output) as command:
            agent.probe(self.config)
            self.assertNotIn('ExecMainExitTimestampMonotonic', ' '.join(command.call_args.args[0]))

    def test_receipt_survives_active_run_and_reboot_without_changing_age(self):
        for state in ['activating', 'active', 'deactivating', 'inactive']:
            self.probe(state)
            self.assertEqual(json.loads(self.path.read_text()), self.success)

    def test_failed_attempt_stays_failed_during_retry(self):
        failed = writer.result_record(self.config['unit'], self.success, False, time.time()-1)
        writer.write_record(self.path, failed)
        self.assertEqual(failed['last_success'], self.success['last_success'])
        for state in ['inactive', 'activating']:
            with self.assertRaises(agent.ProbeFailure): self.probe(state)
        writer.write_record(self.path, writer.result_record(self.config['unit'], failed, True, time.time()-0.5))
        self.probe()

    def test_current_failure_and_missing_unit_override_old_success(self):
        for args in [('failed', 'exit-code', 'loaded'), ('inactive', 'success', 'not-found')]:
            with self.assertRaises(agent.ProbeFailure): self.probe(*args)

    def test_stale_future_missing_and_wrong_unit_evidence_fail(self):
        for change in [{'last_success': time.time()-200}, {'finished': time.time()+200},
                       {'unit': 'other.service'}, {'last_success': None}, {'success': False}]:
            writer.write_record(self.path, dict(self.success, **change))
            with self.assertRaises(agent.ProbeFailure): self.probe('activating')
        self.path.unlink()
        with self.assertRaises(FileNotFoundError): self.probe()

    def test_old_template_rejected_even_inside_any(self):
        bad = dict(self.config); del bad['path']
        with self.assertRaises(ValueError): agent.validate_config({'checks': [bad]})
        with self.assertRaises(ValueError): agent.validate_config({'checks': [{'kind':'any', 'checks':[bad]}]})
        with self.assertRaises(ValueError): agent.validate_config({'checks': [{'kind':'any', 'probes':[bad]}]})
        agent.validate_config({'checks': [{'kind':'any', 'checks':[self.config]}]})
        for age in [0, -1, float('inf')]:
            with self.assertRaises(ValueError): agent.validate_config({'checks': [dict(self.config, max_age=age)]})

    def test_seeding_uses_real_events_and_preserves_latest_failure(self):
        unit = self.config['unit']
        def event(kind, clock, **extra):
            return dict({'UNIT':unit, '_PID':'1', 'MESSAGE_ID':kind, '__REALTIME_TIMESTAMP':str(clock*1000000)}, **extra)
        rows = [event(writer.FINISHED, 10), event(writer.FAILED, 20),
                event(writer.FINISHED, 30, _PID='999'), event(writer.FINISHED, 40, UNIT='other.service')]
        record = writer.seed_record(unit, rows)
        self.assertFalse(record['success']); self.assertEqual(record['last_success'], 10)
        self.assertEqual(record['finished'], 20)
        with self.assertRaises(ValueError): writer.seed_record(unit, [])

    def test_writer_requires_systemd_result_and_seed_never_overwrites(self):
        with patch.object(writer.sys, 'argv', ['job-result.py', self.config['unit'], str(self.path)]), patch.dict(writer.os.environ, {}, clear=True):
            with self.assertRaises(ValueError): writer.main()
        with patch.object(writer.sys, 'argv', ['job-result.py', self.config['unit'], str(self.path), '--seed']):
            with self.assertRaises(ValueError): writer.main()
        self.assertEqual(json.loads(self.path.read_text()), self.success)

    def test_seed_cannot_overwrite_concurrent_job_completion(self):
        with self.assertRaises(FileExistsError):
            writer.write_record(self.path, dict(self.success, success=False), exclusive=True)
        self.assertEqual(json.loads(self.path.read_text()), self.success)


if __name__ == '__main__': unittest.main()

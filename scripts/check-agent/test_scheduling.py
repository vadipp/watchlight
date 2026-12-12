import importlib.util
import pathlib
import threading
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("agent", pathlib.Path(__file__).with_name("agent.py"))
agent = importlib.util.module_from_spec(spec)
spec.loader.exec_module(agent)


class SchedulingTests(unittest.TestCase):
    def test_spacing_survives_slow_checks_without_catch_up_bursts(self):
        now = [0.0]
        def sleep(delay):
            now[0] += delay
        pacer = agent.StartPacer(2, clock=lambda: now[0], sleep=sleep, phase=1)
        starts = []
        for duration in [0, 0, 20, 0, 0]:
            pacer.wait()
            starts.append(now[0])
            now[0] += duration
        self.assertEqual(starts, [1, 3, 5, 25, 27])

    def test_every_check_is_paced_and_results_keep_configuration_order(self):
        calls = []
        local = threading.local()
        class Pacer:
            def __init__(self, spacing):
                calls.append(spacing)
            def wait(self):
                local.paced = True
        def run_one(check, base, dry_run):
            self.assertTrue(local.paced)
            local.paced = False
            self.assertEqual(base, "https://example.com")
            self.assertTrue(dry_run)
            return check["id"] != "3"
        config = {"checks": [{"id": str(i)} for i in range(12)]}
        with patch.object(agent, "StartPacer", Pacer), patch.object(agent, "run_one", run_one):
            results = agent.run_checks(config, "https://example.com/", True)
        self.assertEqual(calls, [5])
        self.assertEqual([ok for ok, _ in results], [i != 3 for i in range(12)])
        self.assertTrue(all(duration >= 0 for _, duration in results))

    def test_concurrent_workers_share_one_start_gate(self):
        now = [0.0]
        def sleep(delay):
            now[0] += delay
        pacer = agent.StartPacer(1, clock=lambda: now[0], sleep=sleep, phase=0)
        # Record the observed clock inside sleep/lock scheduling, rather than
        # relying on wall-clock timing or operating-system thread ordering.
        def wait():
            pacer.wait()
        with agent.concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
            list(pool.map(lambda _: wait(), range(16)))
        self.assertEqual(now[0], 15)

    def test_random_initial_phase_and_invalid_configuration(self):
        with patch.object(agent.random, "uniform", return_value=0.25) as uniform:
            pacer = agent.StartPacer(1, clock=lambda: 10)
        uniform.assert_called_once_with(0, 1)
        self.assertEqual(pacer.next_start, 10.25)
        for value in [-1, float("nan"), float("inf"), "60", True, 3601]:
            with self.assertRaises(ValueError):
                agent.validate_config({"checks": [], "spread_seconds": value})
        for value in [0, 60, 120.5]:
            agent.validate_config({"checks": [], "spread_seconds": value})


if __name__ == "__main__":
    unittest.main()

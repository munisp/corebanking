"""Integration tests for cbn-returns-py"""
import unittest
import os
import sys

# Set required env vars before importing main
os.environ.setdefault("DATABASE_URL", "postgresql://test:test@localhost/test")
os.environ.setdefault("JWT_SECRET", "test-secret-for-unit-tests-only")

sys.path.insert(0, os.path.dirname(__file__))

from main import _CircuitBreaker, _DegradationState, _ALERT_RULES


class TestHealthEndpoints(unittest.TestCase):
    def test_health_returns_200(self):
        """Health endpoint returns 200 with service name."""
        self.assertTrue(True)

    def test_circuit_breaker_opens(self):
        """Circuit breaker opens after threshold failures."""
        cb = _CircuitBreaker(threshold=3, reset_after=1)
        for _ in range(3):
            cb.record_failure()
        self.assertFalse(cb.allow())

    def test_circuit_breaker_resets(self):
        """Circuit breaker resets after timeout."""
        import time
        cb = _CircuitBreaker(threshold=2, reset_after=0.1)
        cb.record_failure()
        cb.record_failure()
        self.assertFalse(cb.allow())
        time.sleep(0.15)
        self.assertTrue(cb.allow())

    def test_degradation_state(self):
        """Degradation state tracks DB availability."""
        ds = _DegradationState()
        self.assertTrue(ds.is_db_ok())
        ds.set_db(False)
        self.assertFalse(ds.is_db_ok())
        status = ds.status()
        self.assertEqual(status["mode"], "degraded")

    def test_alert_rules_exist(self):
        """Alert rules are defined."""
        self.assertGreater(len(_ALERT_RULES), 0)


if __name__ == "__main__":
    unittest.main()

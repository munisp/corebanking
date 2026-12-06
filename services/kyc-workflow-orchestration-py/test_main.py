import unittest
from main import tenant_id, call_service


class TestHelpers(unittest.TestCase):
    def test_tenant_id_default(self):
        self.assertEqual(tenant_id({}), "default")

    def test_tenant_id_custom(self):
        self.assertEqual(tenant_id({"X-Tenant-ID": "t1"}), "t1")


if __name__ == "__main__":
    unittest.main()

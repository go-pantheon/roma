"""Offline guards. No socket or service is touched."""
import unittest

import run


class Guards(unittest.TestCase):
    def test_identity(self):
        token = "a"*32
        hosts = ",".join(f"127.0.0.1:{p}" for p in range(50000, 50003))
        uri = (f"mongodb://{hosts}/?replicaSet=d2_{token}"
               "&w=majority&readConcernLevel=majority&readPreference=primary")
        env = dict(D2_LAB_ID=token, D2_MONGO_URI=uri, D2_ETCD_ENDPOINT="127.0.0.1:50003",
                   D2_REDIS_ADDR="127.0.0.1:50004", D2_REDIS_PASSWORD="a"*48)
        self.assertEqual(run.fixture.endpoints(env)[0], token)
        for key, value in [
            ("D2_LAB_ID", ""), ("D2_LAB_ID", "b"*32),
            ("D2_MONGO_URI", uri.replace("50000", "27017")),
            ("D2_MONGO_URI", uri.replace("127.0.0.1", "192.0.2.1")),
            ("D2_MONGO_URI", uri.replace("w=majority", "w=1")),
            ("D2_REDIS_ADDR", "127.0.0.1:6379"), ("D2_ETCD_ENDPOINT", "127.0.0.1:2379"),
            ("D2_REDIS_ADDR", env["D2_ETCD_ENDPOINT"]),
        ]:
            with self.subTest(key=key), self.assertRaises(RuntimeError):
                run.fixture.endpoints({**env, key: value})

    def test_missing_evidence(self):
        with self.assertRaisesRegex(SystemExit, "incomplete"):
            run.validate_log("--- PASS: TestCanary", False)


if __name__ == "__main__":
    unittest.main()

import os
import tempfile
import unittest

from decrypt_wechat import configure_private_workdir


class PrivateWorkdirTests(unittest.TestCase):
    def test_all_reader_caches_stay_inside_sync_workdir(self):
        old_tempdir = tempfile.tempdir
        old_values = {
            key: os.environ.get(key)
            for key in ("TMP", "TEMP", "WECHATAUTO_KEYS_DIR")
        }
        with tempfile.TemporaryDirectory(prefix="wechat-sync-test-") as temp:
            try:
                root = configure_private_workdir(temp)
                self.assertEqual(tempfile.gettempdir(), root)
                self.assertEqual(os.environ["TMP"], root)
                self.assertEqual(os.environ["TEMP"], root)
                self.assertEqual(
                    os.environ["WECHATAUTO_KEYS_DIR"],
                    os.path.join(root, "keys"),
                )

                account_cache = os.path.join(
                    tempfile.gettempdir(), "wechatauto_db", "test-account", "keys.json"
                )
                self.assertEqual(os.path.commonpath((root, account_cache)), root)
            finally:
                tempfile.tempdir = old_tempdir
                for key, value in old_values.items():
                    if value is None:
                        os.environ.pop(key, None)
                    else:
                        os.environ[key] = value


if __name__ == "__main__":
    unittest.main()

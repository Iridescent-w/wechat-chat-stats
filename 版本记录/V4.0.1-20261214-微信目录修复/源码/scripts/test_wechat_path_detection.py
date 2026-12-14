import os
import sys
import unittest
from pathlib import Path
from unittest.mock import patch


project_root = Path(__file__).resolve().parents[1]
runtime_site = Path(
    os.environ.get(
        "WECHAT_RUNTIME_SITE",
        str(project_root / "runtime" / "Lib" / "site-packages"),
    )
)
sys.path.insert(0, str(runtime_site))

from wechatauto import db  # noqa: E402


class WeChatPathDetectionTests(unittest.TestCase):
    def test_drive_roots_remain_absolute(self):
        self.assertEqual(db._abs_root("D:\\"), "D:\\")
        self.assertEqual(db._abs_root("D:"), "D:\\")
        self.assertEqual(db._abs_root("D:\\\\"), "D:\\")

    def test_unc_share_root_remains_absolute(self):
        self.assertEqual(
            db._abs_root("\\\\server\\share\\"),
            "\\\\server\\share\\",
        )

    def test_config_path_with_repeated_trailing_separator(self):
        self.assertEqual(
            db._extract_path_from_config("savePath = D:\\\\"),
            "D:\\",
        )

    def test_locates_account_under_drive_root(self):
        root = "D:\\"
        data_root = "D:\\xwechat_files"
        account = data_root + "\\wxid_test"
        known_dirs = {
            root,
            data_root,
            account + "\\db_storage",
        }
        listings = {
            root: ["xwechat_files"],
            data_root: ["wxid_test"],
        }

        def isdir(path):
            return os.path.normcase(os.path.normpath(path)) in {
                os.path.normcase(os.path.normpath(item))
                for item in known_dirs
            }

        def listdir(path):
            key = os.path.normcase(os.path.normpath(path))
            return next(
                (
                    names
                    for directory, names in listings.items()
                    if os.path.normcase(os.path.normpath(directory)) == key
                ),
                [],
            )

        with patch.object(db.os.path, "isdir", side_effect=isdir), patch.object(
            db.os, "listdir", side_effect=listdir
        ):
            self.assertEqual(db._locate_account_root(root), data_root)
            self.assertEqual(db._locate_account_root("D:"), data_root)


if __name__ == "__main__":
    unittest.main()

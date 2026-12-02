# Copyright 2023 Flant JSC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import importlib.util
import logging
import sys
import tempfile
import types
import unittest
from pathlib import Path
from unittest import mock


class ResourceResponse:
    def __init__(self, names):
        self.resources = [types.SimpleNamespace(name=name) for name in names]


class CleanerTest(unittest.TestCase):
    def setUp(self):
        self.linstor = types.ModuleType("linstor")
        self.linstor.Linstor = mock.Mock()
        self.linstor.responses = types.SimpleNamespace(ResourceResponse=ResourceResponse)
        spec = importlib.util.spec_from_file_location("cleaner", Path(__file__).parents[1] / "cleaner.py")
        self.cleaner = importlib.util.module_from_spec(spec)
        with mock.patch.dict(sys.modules, {"linstor": self.linstor}):
            spec.loader.exec_module(self.cleaner)
        self.tempdir = tempfile.TemporaryDirectory()
        self.addCleanup(self.tempdir.cleanup)
        self.root = Path(self.tempdir.name)
        self.cleaner.BASE_RES_PATH = str(self.root)
        (self.root / "active.res").touch()
        (self.root / "orphan.res").touch()
        (self.root / "other.txt").touch()

    def run_cleaner(self, response):
        connection = mock.Mock()
        connection.get_resource_list.return_value = response
        with mock.patch.object(self.cleaner, "LinstorConnection", return_value=connection):
            self.cleaner.process_res_files(logging.INFO)

    def test_timeout_and_invalid_responses_preserve_resource_files(self):
        for response in (None, [], [object()]):
            with self.subTest(response=response):
                self.run_cleaner(response)
                self.assertTrue((self.root / "active.res").exists())
                self.assertTrue((self.root / "orphan.res").exists())

    def test_valid_resource_list_removes_only_orphan(self):
        self.run_cleaner([ResourceResponse(["active"])])
        self.assertTrue((self.root / "active.res").exists())
        self.assertFalse((self.root / "orphan.res").exists())
        self.assertTrue((self.root / "other.txt").exists())

    def test_valid_empty_resource_list_removes_resource_files(self):
        self.run_cleaner([ResourceResponse([])])
        self.assertFalse((self.root / "active.res").exists())
        self.assertFalse((self.root / "orphan.res").exists())
        self.assertTrue((self.root / "other.txt").exists())

    def test_client_timeout_is_60_seconds(self):
        self.cleaner.LinstorConnection(logging.INFO)
        self.linstor.Linstor.assert_called_once_with(
            "linstor+ssl://linstor.d8-sds-replicated-volume.svc:3371", timeout=60
        )

    def test_request_timeout_preserves_files_after_retries(self):
        client = self.linstor.Linstor.return_value
        client.resource_list.side_effect = TimeoutError("request timed out")
        self.cleaner.process_res_files(logging.INFO)
        self.assertEqual(client.resource_list.call_count, 5)
        client.disconnect.assert_called_once()
        self.assertTrue((self.root / "active.res").exists())
        self.assertTrue((self.root / "orphan.res").exists())


if __name__ == "__main__":
    unittest.main()

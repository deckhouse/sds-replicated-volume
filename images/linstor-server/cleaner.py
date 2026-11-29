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

import argparse
import logging
import sched
import time
from pathlib import Path
from typing import List

import linstor

BASE_RES_PATH = "/var/lib/linstor.d/"
RES_FILES_MASK = "*.res"
LINSTOR_REQUEST_TIMEOUT_SECONDS = 60

logging.basicConfig(format="%(asctime)s - %(name)s - %(levelname)s - %(message)s", level=logging.INFO)


def singleton(class_):
    instances = {}

    def get_instance(*args, **kwargs):
        if class_ not in instances:
            instances[class_] = class_(*args, **kwargs)
        return instances[class_]

    return get_instance


@singleton
class LinstorConnection:
    def __init__(self, log_level) -> None:
        # In pod hardcoded. TODO: we can use linstor.Config.get_section('global') instead
        self.__conn = linstor.Linstor(
            "linstor+ssl://linstor.d8-sds-replicated-volume.svc:3371",
            timeout=LINSTOR_REQUEST_TIMEOUT_SECONDS,
        )
        self.__conn.keyfile = '/etc/linstor/client/tls.key'
        self.__conn.cafile = '/etc/linstor/client/ca.crt'
        self.__conn.certfile = '/etc/linstor/client/tls.crt'
        self.__log_level = log_level

    def get_resource_list(self, retries=5):
        logger = logging.getLogger()
        logger.setLevel(self.__log_level)
        try:
            self.__conn.connect()
        except Exception as e:
            logger.error(f"error while connect linstor rest service linstor.d8-sds-replicated-volume.svc:3371 ({e})")
            return None

        for i in range(retries):
            try:
                result = self.__conn.resource_list()
            except Exception as e:
                logger.debug(f"try retrieve list resource from Linstor {i} time ({e})")
                continue
            else:
                break
        else:
            logger.error("couldn't request resource list from linstor")
            result = None
        self.__conn.disconnect()
        return result


def get_res_files() -> List[str]:
    files = Path(BASE_RES_PATH).glob(RES_FILES_MASK)
    return list(files)


def process_res_files(log_level):
    logger = logging.getLogger()
    logger.setLevel(log_level)
    res_files = get_res_files()
    logger.debug(f"get {len(res_files)} *.res files in {BASE_RES_PATH}")

    lin_con = LinstorConnection(log_level)
    rest_response = lin_con.get_resource_list()
    if not isinstance(rest_response, list) or not rest_response or not isinstance(
        rest_response[0], linstor.responses.ResourceResponse
    ):
        logger.error("Skipping resource cleanup: no valid resource list from LINSTOR")
        return

    rest_list = {r.name for r in rest_response[0].resources}
    logger.debug(f"received {len(rest_list)} resources from LINSTOR REST API")

    res_to_remove = [res for res in res_files if res.stem not in rest_list]
    logger.info(f"founded {len(res_to_remove)} resources to remove")
    for f in res_to_remove:
        try:
            f.unlink()
        except OSError as exc:
            logger.warning("Could not remove resource file %s: %s", f, exc)
            continue


def main(interval: int, debug: bool):
    log_level = logging.INFO
    if debug:
        log_level = logging.DEBUG
    scheduler = sched.scheduler(time.time, time.sleep)

    def run_periodically():
        logger = logging.getLogger()
        print("run_periodically")
        logger.debug("start new iteration")
        process_res_files(log_level)
        scheduler.enter(interval, 1, run_periodically)

    scheduler.enter(interval, 1, run_periodically)
    scheduler.run()


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--interval", type=int, help="Interval in seconds", default=60, required=False)
    parser.add_argument("--debug", action="store_true", help="Enable debug logging", required=False)
    args = parser.parse_args()

    main(args.interval, args.debug)

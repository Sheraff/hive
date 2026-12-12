"""Exercise vm.sh stop on an unreaped child without booting a guest."""

import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile

with tempfile.TemporaryDirectory() as work:
    cache = Path(work) / "cache"
    (Path(work) / "data").mkdir()
    cache.symlink_to(Path(work) / "data", target_is_directory=True)
    env = dict(os.environ, HIVE_VM_CACHE=str(cache), HIVE_VM_NAME="")
    pidfile = cache / "run" / "qemu.pid"
    pidfile.parent.mkdir()

    # Give the child the same pidfile argument as QEMU. Delay wait() until
    # stop exits, so /proc/PID remains for the entire five-second grace period
    # if stop mistakes a zombie for a running guest.
    command = [sys.executable, "-c", "import time; time.sleep(10)", "-pidfile", pidfile]
    with subprocess.Popen(command) as child:
        pidfile.write_text(str(child.pid))
        stop = [Path(__file__).with_name("vm.sh"), "stop"]
        subprocess.run(stop, env=env, check=True, timeout=4)
        assert child.wait(timeout=1) == -signal.SIGTERM
        assert not pidfile.parent.exists()

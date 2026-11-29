"""SSH helpers, dev only: SQL on fusionpbx-dev at db3 (the leader) and fs_cli on f1-dev."""
import subprocess

import topology as T

ALLOWED_HOSTS = {T.FS_HOST, T.DB_LEADER, "db4.emaktalk.com"}


def ssh(host: str, command: str, stdin: str | None = None, check: bool = True, timeout: int = 120) -> str:
    if host not in ALLOWED_HOSTS:
        raise SystemExit(f"refusing host {host}")
    user = "debian@" if host == T.FS_HOST else ""
    r = subprocess.run(["ssh", "-o", "BatchMode=yes", f"{user}{host}", command], input=stdin, capture_output=True,
                       text=True, encoding="utf-8", timeout=timeout)
    if check and r.returncode != 0:
        raise RuntimeError(f"{host}: {command[:80]}: {r.stderr.strip()[:2000]}")
    return r.stdout


def sql(text: str, db: str = T.DB_NAME, host: str = T.DB_LEADER) -> str:
    if db != "fusionpbx-dev":
        raise SystemExit("dev database only")
    return ssh(host, f"psql -U fusionpbx -d {db} -X -At -q -v ON_ERROR_STOP=1", stdin=text).strip()


def fs_cli(command: str) -> str:
    if command.strip().startswith("fsctl loglevel"):
        raise SystemExit("never run fsctl loglevel")  # a bare one disables FreeSWITCH's logging
    return ssh(T.FS_HOST, "sudo fs_cli -x " + "'" + command.replace("'", "'\\''") + "'").strip()

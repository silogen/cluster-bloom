"""Bloom waits for apt and leaves the apt sources of the operator alone."""
import fcntl
import multiprocessing
import os
import shutil
import subprocess
import time
from pathlib import Path

import pytest
import yaml
from ansible_runner import run

from conftest import is_running_in_docker

PLAYBOOKS = Path(__file__).resolve().parents[3] / "pkg/ansible/runtime/playbooks"
PREPARE_NODE = PLAYBOOKS / "tasks/prepare_node"
SOURCES = Path("/etc/apt/sources.list.d")

DPKG_LOCK = "/var/lib/dpkg/lock-frontend"
LISTS_LOCK = "/var/lib/apt/lists/lock"
APT_LOCKS = [
    DPKG_LOCK,
    "/var/lib/dpkg/lock",
    LISTS_LOCK,
    "/var/cache/apt/archives/lock",
]

ROCM_LIST = SOURCES / "rocm.list"
AMDGPU_LIST = SOURCES / "amdgpu.list"
ROCM_SOURCES = SOURCES / "rocm.sources"
AMD_SMI_LIST = SOURCES / "bloom-amd-smi.list"
DRIVER_DIR = Path("/var/lib/bloom/driver-install")
OPERATOR_SOURCE = "# source of the operator\n"


@pytest.fixture(scope="module", autouse=True)
def apt_container():
    """Refuse to run outside a container, before another fixture touches apt."""
    if not is_running_in_docker():
        pytest.fail(
            "SAFETY CHECK FAILED: \n"
            "These tests modify /etc/apt and should only run in containers.\n"
            "Run tests using: ./run_tests_docker.sh"
        )


def tasks_in(tasks):
    """Every task in a task list, with the tasks inside blocks."""
    for task in tasks or []:
        yield task
        for section in ("block", "rescue", "always"):
            yield from tasks_in(task.get(section))


def named_tasks(filename, *names):
    tasks = yaml.safe_load((PREPARE_NODE / filename).read_text())
    found = [t for t in tasks if t["name"] in names]
    assert [t["name"] for t in found] == list(names)
    for task in tasks_in(found):
        if "until" in task:
            task["delay"] = 1
    return found


def _hold(path, seconds, ready):
    with open(path, "a") as lock:
        fcntl.lockf(lock, fcntl.LOCK_EX)
        ready.set()
        time.sleep(seconds)


@pytest.fixture
def hold_lock():
    """Hold an apt lock in another process, the way apt and dpkg do."""
    holders = []

    def _start(path, seconds):
        ready = multiprocessing.Event()
        holder = multiprocessing.Process(target=_hold, args=(path, seconds, ready))
        holder.start()
        holders.append(holder)
        assert ready.wait(5)
        return holder

    yield _start

    for holder in holders:
        holder.kill()
        holder.join()


@pytest.fixture
def play(tmp_path):
    """Run tasks next to a copy of prepare_node that waits for 3 seconds."""
    tasks_dir = tmp_path / "prepare_node"
    shutil.copytree(PREPARE_NODE, tasks_dir)
    wait = tasks_dir / "wait_apt_locks.yaml"
    text = wait.read_text()
    assert "retries: 60\n" in text and "delay: 5\n" in text
    wait.write_text(
        text.replace("retries: 60\n", "retries: 3\n").replace("delay: 5\n", "delay: 1\n")
    )

    def _run(tasks, extravars=None, cmdline=None):
        playbook = tasks_dir / "play.yaml"
        playbook.write_text(yaml.safe_dump([{
            "hosts": "localhost",
            "connection": "local",
            "gather_facts": False,
            "tasks": tasks,
        }]))
        return run(
            private_data_dir=str(tmp_path),
            playbook=str(playbook),
            extravars=extravars or {},
            cmdline=cmdline,
        )

    return _run


@pytest.fixture
def real_modules(monkeypatch, tmp_path):
    """Run command and shell for real instead of the mocks in library/."""
    config = tmp_path / "ansible.cfg"
    config.touch()
    monkeypatch.setenv("ANSIBLE_LIBRARY", "/nonexistent")
    monkeypatch.setenv("ANSIBLE_CONFIG", str(config))


@pytest.fixture
def stub(monkeypatch, tmp_path):
    """Put a shell script in front of a command on PATH."""
    bin_dir = tmp_path / "bin"
    bin_dir.mkdir()
    monkeypatch.setenv("PATH", f"{bin_dir}:{os.environ['PATH']}")

    def _write(name, script):
        path = bin_dir / name
        path.write_text(f"#!/bin/sh\n{script}\n")
        path.chmod(0o755)

    return _write


@pytest.fixture
def no_sources():
    """The source files that a test creates. An existing file is never touched."""
    files = [
        SOURCES / "kitware.list", ROCM_LIST, AMDGPU_LIST, ROCM_SOURCES, AMD_SMI_LIST,
    ]
    existing = [str(source) for source in files if source.exists()]
    if existing:
        pytest.fail(f"SAFETY CHECK FAILED: refuse to overwrite {existing}")
    SOURCES.mkdir(parents=True, exist_ok=True)
    yield files
    for source in files:
        source.unlink(missing_ok=True)


@pytest.fixture
def operator_sources(no_sources):
    for source in no_sources:
        source.write_text(OPERATOR_SOURCE)
    return no_sources


def finished_tasks(result):
    return [
        e["event_data"]["task"] for e in result.events
        if e["event"] in ("runner_on_ok", "runner_on_failed")
    ]


def test_fixture_refuses_an_existing_source(request):
    SOURCES.mkdir(parents=True, exist_ok=True)
    with open(ROCM_LIST, "x") as source:
        source.write("# not from a test\n")
    try:
        with pytest.raises(pytest.fail.Exception, match="refuse to overwrite"):
            request.getfixturevalue("operator_sources")
        assert ROCM_LIST.read_text() == "# not from a test\n"
    finally:
        ROCM_LIST.unlink()


@pytest.mark.parametrize("path", APT_LOCKS)
def test_wait_continues_after_the_holder_releases_the_lock(hold_lock, play, path):
    holder = hold_lock(path, 2)

    result = play([{"include_tasks": "wait_apt_locks.yaml"}])

    assert result.rc == 0, result.stdout.read()
    assert not holder.is_alive()


def test_packages_stops_and_keeps_the_holder(hold_lock, play):
    holder = hold_lock(DPKG_LOCK, 120)
    inode = os.stat(DPKG_LOCK).st_ino

    result = play([{"include_tasks": "packages.yaml"}], {"FIX_DNS": False})

    output = result.stdout.read()
    assert result.rc != 0
    assert f"{DPKG_LOCK} " in output and f" {holder.pid}" in output
    assert "Do not delete the lock file" in output
    assert "Stop the apt timers" not in finished_tasks(result)
    assert holder.is_alive()
    assert os.stat(DPKG_LOCK).st_ino == inode


def test_wait_stops_if_it_cannot_read_the_locks(play, real_modules, stub):
    stub("lslocks", "echo 'lslocks: no /proc' >&2; exit 1")

    result = play([{"include_tasks": "wait_apt_locks.yaml"}])

    output = result.stdout.read()
    assert result.rc != 0
    assert "lslocks: no /proc" in output
    assert "RETRYING" not in output


def test_gpu_tag_waits_before_the_first_apt_work(hold_lock, play):
    """--tags gpu skips packages.yaml and its wait."""
    tasks = yaml.safe_load((PREPARE_NODE / "gpu_driver_only.yaml").read_text())
    first_apt = [t["name"] for t in tasks].index("Install DKMS build prerequisites")
    hold_lock(DPKG_LOCK, 120)

    result = play(
        tasks[:first_apt + 1],
        {
            "gpu_driver_policy_checked": True,
            "gpu_driver_policy_state": "none",
            "gpu_driver_target": {"InstallerVersion": "31.40"},
            "ubuntu_codename": {"stdout": "noble"},
        },
    )

    assert result.rc != 0
    assert "Do not delete the lock file" in result.stdout.read()
    assert finished_tasks(result)[-1] == "Stop because another process holds an apt lock"


def test_packages_keeps_the_sources_of_the_operator(play, operator_sources):
    result = play([{"include_tasks": "packages.yaml"}], {"FIX_DNS": False})

    assert result.rc == 0, result.stdout.read()
    assert "Install required packages" in finished_tasks(result)
    assert [s.read_text() for s in operator_sources] == [OPERATOR_SOURCE] * len(operator_sources)


def test_dry_run_does_not_wait_for_the_lock(hold_lock, play):
    hold_lock(DPKG_LOCK, 120)

    result = play(
        [{"include_tasks": "packages.yaml"}], {"FIX_DNS": False}, cmdline="--check"
    )

    assert result.rc == 0, result.stdout.read()


@pytest.fixture
def apt_source(tmp_path, monkeypatch):
    """Let apt read one source list that the test writes, and no other source."""
    source = tmp_path / "test.list"
    source.touch()
    apt_conf = tmp_path / "apt.conf"
    apt_conf.write_text(
        f'Dir::Etc::sourcelist "{source}"; Dir::Etc::sourceparts "/dev/null";'
    )
    monkeypatch.setenv("APT_CONFIG", str(apt_conf))
    return source


def test_cache_update_waits_for_the_lists_lock(hold_lock, play, real_modules, apt_source):
    hold_lock(LISTS_LOCK, 5)

    result = play(named_tasks("packages.yaml", "Update apt cache with timeout"))

    assert result.rc == 0, result.stdout.read()


def test_cache_update_fails_on_an_unreachable_source(play, real_modules, apt_source):
    apt_source.write_text("deb http://127.0.0.1:1/x stable main\n")

    result = play(named_tasks("packages.yaml", "Update apt cache with timeout"))

    output = result.stdout.read()
    assert result.rc != 0
    assert "Failed to fetch http://127.0.0.1:1/x" in output
    assert '"attempts": 3' in output


@pytest.fixture
def install_package(play, real_modules, no_sources, tmp_path):
    """Install a package that ships apt sources, as amdgpu-install does."""
    DRIVER_DIR.mkdir(parents=True, exist_ok=True)

    def _install(version, depends=""):
        package = tmp_path / f"pkg{version}"
        (package / "DEBIAN").mkdir(parents=True)
        for shipped in (AMDGPU_LIST, ROCM_LIST):
            target = package / shipped.relative_to("/")
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(f"# source of package {version}\n")
        (package / "DEBIAN/conffiles").write_text(f"{AMDGPU_LIST}\n{ROCM_LIST}\n")
        (package / "DEBIAN/control").write_text(
            f"Package: bloom-test-installer\nVersion: {version}\nArchitecture: all\n"
            f"{depends}Maintainer: test <test@example.com>\nDescription: test\n"
        )
        deb = DRIVER_DIR / f"bloom-test-installer_{version}.deb"
        subprocess.run(["dpkg-deb", "--build", package, deb], check=True)
        return play(
            named_tasks(
                "gpu_driver_only.yaml",
                "Install production amdgpu-install repository package",
            ),
            {"gpu_driver_needs_install": True, "gpu_driver_deb_package": deb.name},
        )

    yield _install

    subprocess.run(["dpkg", "--purge", "bloom-test-installer"])
    shutil.rmtree(DRIVER_DIR)


def test_installer_adds_only_the_driver_source(install_package):
    result = install_package("1")

    assert result.rc == 0, result.stdout.read()
    assert AMDGPU_LIST.read_text() == "# source of package 1\n"
    assert not ROCM_LIST.exists()


def test_installer_keeps_the_sources_of_the_operator(install_package, operator_sources):
    result = install_package("1")

    assert result.rc == 0, result.stdout.read()
    assert [s.read_text() for s in operator_sources] == [OPERATOR_SOURCE] * len(operator_sources)


def test_installer_upgrade_replaces_its_own_source(install_package):
    assert install_package("1").rc == 0

    result = install_package("2")

    assert result.rc == 0, result.stdout.read()
    assert AMDGPU_LIST.read_text() == "# source of package 2\n"
    assert not ROCM_LIST.exists()


def test_installer_restores_its_source_after_the_operator_deletes_it(
    install_package, tmp_path
):
    """The message for a conflict tells the operator to delete the file."""
    assert install_package("1").rc == 0
    AMDGPU_LIST.unlink()
    shutil.rmtree(tmp_path / "pkg1")

    result = install_package("1")

    assert result.rc == 0, result.stdout.read()
    assert AMDGPU_LIST.read_text() == "# source of package 1\n"


def test_installer_waits_for_the_archives_lock(hold_lock, install_package):
    holder = hold_lock("/var/cache/apt/archives/lock", 5)

    result = install_package("1")

    assert result.rc == 0, result.stdout.read()
    assert not holder.is_alive()


def test_installer_does_not_retry_other_errors(install_package):
    result = install_package("1", depends="Depends: bloom-no-such-package\n")

    output = result.stdout.read()
    assert result.rc != 0
    assert "bloom-no-such-package" in output
    assert "RETRYING" not in output


def test_other_driver_release_stops_the_run(play):
    result = play(
        named_tasks("gpu_driver_only.yaml", "Validate production amdgpu-dkms candidate"),
        {
            "gpu_driver_needs_install": True,
            "gpu_driver_deb_package": "amdgpu-install.deb",
            "gpu_driver_target": {
                "DriverRelease": "2", "DKMSModuleVersion": "2", "DKMSPackageCode": "200",
            },
            "gpu_driver_candidate_version_fresh": {"stdout": "1:1.0.100"},
        },
    )

    output = result.stdout.read()
    assert result.rc != 0
    assert f"Bloom keeps an existing {AMDGPU_LIST}" in output


ROCM_URL = "https://repo.radeon.com/rocm/apt/7.2.3"
OPERATOR_KEY = "/etc/apt/keyrings/rocm.gpg"
DEB822 = (
    f"Types: deb\nURIs: {ROCM_URL}\nSuites: noble\nComponents: main\n"
    f"Signed-By: {OPERATOR_KEY}\n"
)


@pytest.mark.parametrize("path, content, bloom_writes", [
    (ROCM_LIST, f"deb [signed-by={OPERATOR_KEY}] {ROCM_URL} noble main\n", False),
    (ROCM_LIST, f"deb [signed-by={OPERATOR_KEY}] {ROCM_URL}/ noble main\n", False),
    (ROCM_SOURCES, DEB822, False),
    (ROCM_SOURCES, f"Enabled: no\n{DEB822}", True),
    (ROCM_LIST, f"# deb [signed-by={OPERATOR_KEY}] {ROCM_URL} noble main\n", True),
    (ROCM_LIST, f"deb [signed-by={OPERATOR_KEY}] {ROCM_URL}0 noble main\n", True),
    (ROCM_LIST, f"deb [signed-by={OPERATOR_KEY}] {ROCM_URL} jammy main\n", True),
    (None, None, True),
], ids=[
    "list", "slash", "deb822", "disabled", "comment", "version", "suite", "no-source",
])
def test_amd_smi_uses_the_rocm_source_of_the_operator(
    play, real_modules, no_sources, path, content, bloom_writes
):
    """apt reads no source at all if two files set different keys for one repository."""
    if path:
        path.write_text(content)
    tasks = yaml.safe_load((PREPARE_NODE / "gpu_host_tools.yaml").read_text())
    names = [t["name"] for t in tasks]
    tasks = tasks[
        names.index("Configure standalone AMD-SMI repository coordinates"):
        names.index("Refresh standalone AMD-SMI repository metadata")
    ]
    # The key needs a network.
    tasks = [t for t in tasks if "get_url" not in t and "gpg --dearmor" not in str(t)]
    extravars = {
        "gpu_amd_smi_before": {"rc": 1},
        "gpu_driver_effective": {"HostToolsChannel": "legacy", "PairedROCm": "7.2.3"},
        "ansible_distribution_release": "noble",
        "ansible_distribution_version": "24.04",
    }

    for _ in range(2):  # A second run must give the same files.
        result = play(tasks, extravars)

        assert result.rc == 0, result.stdout.read()
        uris = subprocess.run(
            ["apt-get", "update", "--print-uris"], capture_output=True, text=True
        )
        assert uris.returncode == 0, uris.stderr
        assert f"'{ROCM_URL}/dists/noble/InRelease'" in uris.stdout
        assert AMD_SMI_LIST.exists() == bloom_writes
        assert path is None or path.read_text() == content


@pytest.fixture
def install_driver(play, real_modules, stub, tmp_path):
    """Run the driver installation with a script in place of amdgpu-install."""
    # Another user can create any of these names first.
    blocked = [Path(f"/tmp/bloom_driver_install.{name}") for name in ("apt.conf", "log")]
    for path in blocked:
        path.mkdir()

    def _install(script):
        calls = tmp_path / "calls"
        stub("amdgpu-install", f"echo call >> {calls}\n{script}")
        tasks = named_tasks(
            "gpu_driver_only.yaml",
            "Create a private directory for the driver installation",
            "Install production amdgpu DKMS driver",
            "Fail if production amdgpu DKMS install did not succeed",
        )
        for task in tasks_in(tasks):
            if "nohup" in str(task.get("shell")):
                assert "sleep 10\n" in task["shell"]["cmd"]
                task["shell"]["cmd"] = task["shell"]["cmd"].replace("sleep 10", "sleep 1")
        result = play(
            tasks,
            {"gpu_driver_needs_install": True, "gpu_driver_kernel_packages": ["linux"]},
        )
        assert not Path("/etc/apt/preferences.d/00_bloom_amdgpu_kernel").exists()
        return result, len(calls.read_text().splitlines())

    yield _install

    for path in blocked:
        path.rmdir()
    shutil.rmtree(DRIVER_DIR, ignore_errors=True)


def test_driver_install_retries_a_lock_failure(install_driver, tmp_path):
    result, calls = install_driver(
        f"[ $(wc -l < {tmp_path}/calls) -gt 1 ] && exit 0\n"
        "echo 'E: Could not get lock /var/cache/apt/archives/lock.' >&2; exit 100"
    )

    assert result.rc == 0, result.stdout.read()
    assert calls == 2


def test_driver_install_failure_keeps_a_private_log(install_driver):
    result, calls = install_driver("echo 'E: DKMS build failed'; exit 7")

    output = result.stdout.read()
    log = DRIVER_DIR / "install.log"
    assert result.rc != 0
    assert calls == 1
    assert "exit code\\n7" in output and str(log) in output
    assert log.read_text() == "E: DKMS build failed\n"
    assert (DRIVER_DIR.stat().st_uid, DRIVER_DIR.stat().st_mode & 0o777) == (0, 0o700)


def test_every_apt_task_waits_300_seconds_for_a_lock():
    checked = 0
    for path in PLAYBOOKS.rglob("*.yaml"):
        content = yaml.safe_load(path.read_text())
        if not isinstance(content, list):
            continue
        for task in tasks_in(content):
            command = task.get("command")
            if "apt" not in task and "apt-get" not in str(command):
                continue
            if "--print-uris" in str(command):  # Takes no lock.
                continue
            checked += 1
            where = (path.name, task["name"])
            assert "'Could not get lock' not in" in task.get("until", ""), where
            assert task["retries"] * task["delay"] == 300, where
            # A second timeout inside each attempt would multiply the 300 seconds.
            if "apt" in task:
                assert task["apt"].get("lock_timeout") == 0, where
            else:
                assert "Lock::Timeout" not in str(command), where
                assert task["environment"]["LC_ALL"] == "C", where
    assert checked >= 10

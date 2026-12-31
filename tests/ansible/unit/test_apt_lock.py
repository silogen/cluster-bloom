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
    files = [SOURCES / "kitware.list", ROCM_LIST, AMDGPU_LIST]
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


def test_packages_keeps_the_sources_of_the_operator(play, operator_sources):
    result = play([{"include_tasks": "packages.yaml"}], {"FIX_DNS": False})

    assert result.rc == 0, result.stdout.read()
    assert "Install required packages" in finished_tasks(result)
    assert [s.read_text() for s in operator_sources] == [OPERATOR_SOURCE] * 3


def test_dry_run_does_not_wait_for_the_lock(hold_lock, play):
    hold_lock(DPKG_LOCK, 120)

    result = play(
        [{"include_tasks": "packages.yaml"}], {"FIX_DNS": False}, cmdline="--check"
    )

    assert result.rc == 0, result.stdout.read()


def test_cache_update_waits_for_the_lists_lock(
    hold_lock, play, real_modules, tmp_path, monkeypatch
):
    """DPkg::Lock::Timeout does not cover the lists lock, so the task retries."""
    apt_conf = tmp_path / "no-sources.conf"
    apt_conf.write_text(
        'Dir::Etc::sourcelist "/dev/null"; Dir::Etc::sourceparts "/dev/null";'
    )
    monkeypatch.setenv("APT_CONFIG", str(apt_conf))
    update, = named_tasks("packages.yaml", "Update apt cache with timeout")
    assert update["retries"] == 30
    hold_lock(LISTS_LOCK, 5)

    result = play([update])

    assert result.rc == 0, result.stdout.read()


@pytest.fixture
def install_package(play, real_modules, no_sources, tmp_path):
    """Install a package that ships apt sources, as amdgpu-install does."""
    DRIVER_DIR.mkdir(parents=True, exist_ok=True)

    def _install(version):
        package = tmp_path / f"pkg{version}"
        (package / "DEBIAN").mkdir(parents=True)
        for shipped in (AMDGPU_LIST, ROCM_LIST):
            target = package / shipped.relative_to("/")
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(f"# source of package {version}\n")
        (package / "DEBIAN/conffiles").write_text(f"{AMDGPU_LIST}\n{ROCM_LIST}\n")
        (package / "DEBIAN/control").write_text(
            f"Package: bloom-test-installer\nVersion: {version}\nArchitecture: all\n"
            f"Maintainer: test <test@example.com>\nDescription: test\n"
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
    assert [s.read_text() for s in operator_sources] == [OPERATOR_SOURCE] * 3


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


def test_amdgpu_install_waits_for_the_locks(hold_lock, install_driver):
    """amdgpu-install calls apt-get itself, so it gets the timeout from APT_CONFIG."""
    holder = hold_lock(LISTS_LOCK, 2)

    result, _ = install_driver("apt-config dump DPkg::Lock::Timeout")

    assert result.rc == 0, result.stdout.read()
    assert not holder.is_alive()
    assert (DRIVER_DIR / "install.log").read_text().strip() == 'DPkg::Lock::Timeout "300";'


def test_driver_install_failure_keeps_a_private_log(install_driver):
    result, calls = install_driver("echo 'E: DKMS build failed'; exit 7")

    output = result.stdout.read()
    log = DRIVER_DIR / "install.log"
    assert result.rc != 0
    assert calls == 1
    assert "exit code\\n7" in output and str(log) in output
    assert log.read_text() == "E: DKMS build failed\n"
    assert (DRIVER_DIR.stat().st_uid, DRIVER_DIR.stat().st_mode & 0o777) == (0, 0o700)


def test_every_apt_task_waits_300_seconds():
    checked = 0
    for path in PLAYBOOKS.rglob("*.yaml"):
        content = yaml.safe_load(path.read_text())
        if not isinstance(content, list):
            continue
        for task in tasks_in(content):
            if "apt" in task:
                checked += 1
                assert task["apt"].get("lock_timeout") == 300, (path.name, task["name"])
            argv = str((task.get("command") or {}).get("argv", "")
                       if isinstance(task.get("command"), dict) else "")
            if "apt-get" in argv:
                checked += 1
                assert "DPkg::Lock::Timeout=300" in argv, (path.name, task["name"])
    assert checked >= 9

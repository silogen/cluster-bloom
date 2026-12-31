"""Unit tests for the exposure of credentials.

Each test runs the real tasks with the real Ansible modules, and then looks for
the secret where another user of the node could see it: the Ansible output
(which bloom writes to bloom.log), the process list and the file modes.
"""
import base64
import os
import stat
from pathlib import Path

import pytest
import yaml

from conftest import is_running_in_docker

JOIN_TOKEN = "K10joinsecret::server:joinsecret"
EXTRA_CONFIG = "etcd-s3-secret-key: extrasecret\n"
BAO_TOKEN = "s.baosecret"
GITEA_TOKEN = "giteasecret"

# kubectl exec runs the pod command on the spot, so that the test covers the
# quoting of the command and what it reads from standard input.
FAKE_KUBECTL = f"""#!/bin/sh
echo "$@" >> $STUB_DIR/kubectl-args
case "$*" in
  *"get secret openbao-keys"*) printf %s {BAO_TOKEN} | base64 ;;
  *"get secret gitea-admin-token"*) printf %s {GITEA_TOKEN} | base64 ;;
  *exec*)
    cat /proc/[0-9]*/cmdline | tr '\\0' ' ' >> $STUB_DIR/processes
    case " $* " in *" -i "*) ;; *) exec < /dev/null ;; esac
    while [ "$1" != "--" ]; do shift; done
    shift
    exec "$@" ;;
esac
"""

FAKE_BAO = """#!/bin/sh
cat /proc/[0-9]*/cmdline | tr '\\0' ' ' >> $STUB_DIR/processes
echo "$BAO_TOKEN" >> $STUB_DIR/bao-token
echo "$@" >> $STUB_DIR/bao-args
echo password-from-bao
"""

FAKE_CURL = """#!/bin/sh
cat /proc/[0-9]*/cmdline | tr '\\0' ' ' >> $STUB_DIR/processes
echo "$@" >> $STUB_DIR/curl-args
cat >> $STUB_DIR/curl-stdin
echo '{"content": "Z2xvYmFsOiB7fQo=", "sha": "abc"}'
"""


def flatten(tasks):
    for task in tasks:
        if "block" in task:
            yield from flatten(task["block"])
        else:
            yield task


@pytest.fixture
def run_tasks(playbook_dir, tmp_path, ansible_runner_factory, monkeypatch):
    """Run the named tasks of a playbook task file, without the mock modules"""
    if not is_running_in_docker():
        pytest.fail("These tests write to /etc/rancher/rke2. Use ./run_tests_docker.sh")
    no_mocks = tmp_path / "no-mocks"
    no_mocks.mkdir()
    monkeypatch.setenv("ANSIBLE_LIBRARY", str(no_mocks))

    def _run(task_file, names, variables):
        source = yaml.safe_load((playbook_dir / "tasks" / task_file).read_text())
        tasks = [task for task in flatten(source) if task.get("name") in names]
        assert len(tasks) == len(names), f"{task_file} does not have all of {names}"
        playbook = tmp_path / "playbook.yaml"
        playbook.write_text(yaml.safe_dump([{
            "hosts": "localhost",
            "connection": "local",
            "gather_facts": False,
            "vars": variables,
            "tasks": tasks,
        }], sort_keys=False))
        result = ansible_runner_factory(str(playbook))
        output = result.stdout.read()
        assert result.rc == 0, f"Playbook failed:\n{output}"
        return output

    return _run


@pytest.fixture
def stubs(tmp_path, monkeypatch):
    """Put fake kubectl, bao, curl and yq commands in place"""
    stub_dir = tmp_path / "stubs"
    stub_dir.mkdir()
    rke2_kubectl = Path("/var/lib/rancher/rke2/bin/kubectl")
    original = rke2_kubectl.read_text()
    rke2_kubectl.write_text(FAKE_KUBECTL)
    for name, script in {
        "kubectl": FAKE_KUBECTL,
        "bao": FAKE_BAO,
        "curl": FAKE_CURL,
        "yq": "#!/bin/sh\n",
    }.items():
        (stub_dir / name).write_text(script)
        (stub_dir / name).chmod(0o755)
    monkeypatch.setenv("STUB_DIR", str(stub_dir))
    monkeypatch.setenv("PATH", f"{stub_dir}:{os.environ['PATH']}")

    yield stub_dir

    rke2_kubectl.write_text(original)


def mode(path):
    return stat.S_IMODE(path.stat().st_mode)


def assert_hidden(secret, text):
    encoded = base64.b64encode(secret.encode()).decode().rstrip("=")
    assert secret not in text
    assert encoded not in text


@pytest.mark.parametrize("task_file", [
    "deploy_cluster/rke2_worker.yaml",
    "deploy_cluster/rke2_control_plane.yaml",
])
def test_rke2_config_hides_the_join_token(fake_rke2_root, run_tasks, task_file):
    """A config.yaml of an older bloom has mode 0644, so start from that"""
    config = fake_rke2_root / "config.yaml"
    config.chmod(0o644)

    output = run_tasks(
        "deploy_cluster/prepare_rke2.yaml",
        ["Create RKE2 config.yaml", "Append extra RKE2 config"],
        {"node_ip": "192.0.2.1", "RKE2_EXTRA_CONFIG": EXTRA_CONFIG},
    )
    output += run_tasks(
        task_file,
        ["Add server and token to RKE2 config"],
        {"SERVER_IP": "192.0.2.1", "JOIN_TOKEN": JOIN_TOKEN},
    )

    assert mode(config) == 0o600
    written = yaml.safe_load(config.read_text())
    assert written["token"] == JOIN_TOKEN
    assert written["etcd-s3-secret-key"] == "extrasecret"
    assert_hidden(JOIN_TOKEN, output)
    assert_hidden("extrasecret", output)


@pytest.fixture
def write_join_command(run_tasks, tmp_path):
    node_token = Path("/var/lib/rancher/rke2/server/node-token")
    node_token.parent.mkdir(parents=True, exist_ok=True)
    node_token.write_text(JOIN_TOKEN + "\n")

    def _write():
        return run_tasks(
            "deploy_cluster/join_command.yaml",
            [
                "Get join token",
                "Restrict additional node command file to its owner",
                "Create additional node command file",
                "Display join information",
            ],
            {
                "BLOOM_DIR": str(tmp_path),
                "DOMAIN": "example.com",
                "node_ip": "192.0.2.1",
                "bloom_effective_user": "root",
            },
        )

    yield _write

    node_token.unlink()


@pytest.mark.parametrize("exists", [True, False])
def test_join_command_file_hides_the_join_token(write_join_command, tmp_path, exists):
    command_file = tmp_path / "additional_node_command.txt"
    if exists:
        command_file.write_text("old\n")
        command_file.chmod(0o644)

    output = write_join_command()

    assert mode(command_file) == 0o600
    assert command_file.read_text().count(f"JOIN_TOKEN: {JOIN_TOKEN}\\n") == 4
    assert_hidden(JOIN_TOKEN, output)
    assert "sudo cat additional_node_command.txt" in output


def test_join_command_file_does_not_change_a_link_target(write_join_command, tmp_path):
    target = tmp_path / "target"
    target.write_text("keep\n")
    target.chmod(0o644)
    os.chown(target, 1234, 1234)
    command_file = tmp_path / "additional_node_command.txt"
    command_file.symlink_to(target)

    write_join_command()

    after = target.stat()
    assert (after.st_uid, after.st_gid, mode(target)) == (1234, 1234, 0o644)
    assert target.read_text() == "keep\n"
    assert not command_file.is_symlink()
    assert mode(command_file) == 0o600
    assert JOIN_TOKEN in command_file.read_text()


@pytest.mark.parametrize("task_file,name", [
    ("deploy_cluster/prepare_rke2.yaml", "Append extra RKE2 config"),
    ("deploy_cluster/rke2_worker.yaml", "Add server and token to RKE2 config"),
    ("deploy_cluster/rke2_control_plane.yaml", "Add server and token to RKE2 config"),
    ("deploy_cluster/join_command.yaml", "Get join token"),
    ("deploy_cluster/join_command.yaml", "Create additional node command file"),
    ("deploy_cluster/docker_registry.yaml", "Write registries.yaml with DockerHub credentials"),
])
def test_credential_tasks_set_no_log(playbook_dir, task_file, name):
    """Not every leak is in the normal output: a failed task prints its
    arguments, and each module writes its arguments to the system journal."""
    source = yaml.safe_load((playbook_dir / "tasks" / task_file).read_text())
    task = next(task for task in flatten(source) if task.get("name") == name)
    assert task.get("no_log") is True


def test_openbao_token_reaches_the_pod_on_standard_input(run_tasks, stubs):
    output = run_tasks(
        "deploy_clusterforge/bootstrap_openbao.yaml",
        [
            "Get OpenBao root token",
            "Read airm CNPG user password from OpenBao",
            "Read aiwb CNPG user password from OpenBao",
        ],
        {},
    )

    assert (stubs / "bao-token").read_text() == f"{BAO_TOKEN}\n" * 2
    assert (stubs / "bao-args").read_text() == (
        "kv get -field=value secrets/airm-cnpg-user-password\n"
        "kv get -field=value secrets/aiwb-cnpg-user-password\n"
    )
    assert_hidden(BAO_TOKEN, (stubs / "kubectl-args").read_text())
    assert_hidden(BAO_TOKEN, (stubs / "processes").read_text())
    assert_hidden(BAO_TOKEN, output)


def test_gitea_token_reaches_the_pod_on_standard_input(run_tasks, stubs):
    output = run_tasks(
        "update/update_config.yaml",
        [
            "Get Gitea admin token",
            "Decode Gitea token",
            "Fetch current values.yaml from cluster-values repo via kubectl exec",
            "Parse current values response",
            "Decode current values.yaml content",
            "Create temporary file for values update",
            "Write current values to temp file",
            "Read updated values content",
            "Encode updated values to base64",
            "Prepare API request body as dict",
            "Commit updated values.yaml to Gitea via kubectl exec",
        ],
        {"NEW_DOMAIN": "new.example.com"},
    )

    header = f"Authorization: token {GITEA_TOKEN}\n"
    assert (stubs / "curl-stdin").read_text() == header * 2
    assert '"branch": "main"' in (stubs / "curl-args").read_text()
    assert_hidden(GITEA_TOKEN, (stubs / "kubectl-args").read_text())
    assert_hidden(GITEA_TOKEN, (stubs / "processes").read_text())
    assert_hidden(GITEA_TOKEN, output)

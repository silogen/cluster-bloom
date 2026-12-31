"""Tests for the ClusterForge release check (check_release.yaml)"""
import os

import pytest
import yaml

# The real file has two spaces before the release.
CLUSTER_VALUES = """clusterForge:
  path: root
  targetRevision:  v2.7.0
"""


@pytest.fixture
def run_check(ansible_runner_factory, tmp_path, monkeypatch):
    """Run the check against a kubectl that serves the given cluster state"""
    # The mock command module gives the same answer to each kubectl call.
    monkeypatch.delenv('ANSIBLE_LIBRARY')
    monkeypatch.delenv('ANSIBLE_CONFIG')
    monkeypatch.setenv('PATH', f"{tmp_path}:{os.environ['PATH']}")

    def _run(requested, succeeded):
        (tmp_path / 'values.yaml').write_text(CLUSTER_VALUES)
        kubectl = tmp_path / 'kubectl'
        kubectl.write_text(f"""#!/bin/sh
echo "$*" >> {tmp_path}/calls
case "$*" in
  "get job gitea-init-job "*) printf '%s' '{succeeded}' ;;
  "get --raw "*/cluster-values/raw/values.yaml) cat {tmp_path}/values.yaml ;;
  *) exit 1 ;;
esac
""")
        kubectl.chmod(0o755)
        result = ansible_runner_factory(
            'tests/ansible/playbooks/test_check_release.yaml',
            {'clusterforge_version': requested},
        )
        return result, (tmp_path / 'calls').read_text()
    return _run


def test_new_cluster_passes_without_reading_cluster_values(run_check):
    result, calls = run_check('v2.7.1', succeeded='')

    assert result.rc == 0
    assert '--raw' not in calls


def test_same_release_passes(run_check):
    result, calls = run_check('v2.7.0', succeeded='1')

    assert result.rc == 0
    assert '--raw' in calls


def test_other_release_stops_and_names_both_releases(run_check):
    result, _ = run_check('v2.7.1', succeeded='1')

    assert result.rc != 0
    message = next(
        e['event_data']['res']['msg'] for e in result.events
        if e['event'] == 'runner_on_failed'
    )
    assert 'v2.7.0' in message and 'v2.7.1' in message


def test_check_runs_before_any_change(playbook_dir):
    setup = playbook_dir / 'tasks/deploy_clusterforge/clusterforge_setup.yaml'
    first = yaml.safe_load(setup.read_text())[0]

    assert first.get('ansible.builtin.include_tasks') == 'check_release.yaml'

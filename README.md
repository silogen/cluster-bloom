# ClusterBloom
> [!IMPORTANT]
> #### *Instructions for installing the AMD Enterprise AI reference stack (for most users) are [here](https://enterprise-ai.docs.amd.com/en/latest/platform-infrastructure/on-premises-installation.html)*

**ClusterBloom** is a tool for deploying and configuring Kubernetes clusters using RKE2, with specialized support for AMD GPU environments. It automates the process of setting up multi-node clusters, configuring storage with Longhorn, and integrating with various tools and services.


## Features

- Automated RKE2 Kubernetes cluster deployment
- Validated AMD GPU driver setup for containerized ROCm workloads
- Disk management and Longhorn storage integration
- Multi-node cluster support with easy node joining
- ClusterForge integration

## Table of Contents

- [Getting Started](#getting-started)
- [Usage](#usage)
- [Supported AMD GPU Drivers](#supported-amd-gpu-drivers)
- [Documentation](#documentation)
- [Configuration](#configuration)
- [Installation Process](#installation-process)
- [Dependencies](#dependencies)

## Supported AMD GPU Drivers

Bloom manages the host AMD GPU kernel driver without installing host ROCm
runtime, HIP, SDK, or workload libraries. Standalone AMD-SMI diagnostics are
installed by default.

For the full GPU driver compatibility table, see
[GPU Driver Support](docs/gpu-driver-support.md#supported-version-matrix).

## Documentation

- [Documentation Index](docs/README.md) — Complete documentation by deployment and operations topic.
- [AMD GPU Driver and Container ROCm Support](docs/rocm-support.md) — Host-driver policy and Kubernetes GPU integration.
- [GPU Driver Support](docs/gpu-driver-support.md) — Driver detection, installation, validation, and recovery behavior.
- [GPU Driver Installation Quick Reference](GPU_AND_ROCM_INSTALLATION.md) — Driver policy, configuration, and host verification commands.
- [Configuration Reference](docs/configuration-reference.md) — All supported Bloom configuration fields.
- [Storage Management](docs/storage-management.md) — Disk preparation, cleanup preflight, Longhorn integration, and recovery behavior.
- [Cluster Teardown](docs/cluster-teardown.md) — Multi-node cleanup order for HA control plane and worker clusters.
- [Installation Guide](docs/installation-guide.md) — End-to-end deployment procedure.
- [Product Requirements](docs/PRD.md) — Product scope, requirements, and supported GPU policy.

## Getting Started

### Download and Setup

1. Download the latest bloom binary:
```sh
wget https://github.com/silogen/cluster-bloom/releases/download/<version>/bloom
```

2. Make the binary executable:
```sh
chmod +x bloom
```

## Usage

### Configuration

Write a `bloom.yaml` config file, then run:

```sh
sudo ./bloom cli bloom.yaml
```

See `./bloom --help` for the full configuration field reference, or `docs/configuration-reference.md`.

### Additional Node Setup

After setting up the first node, it will generate a command in `additional_node_command.txt` that you can run on other nodes to join them to the cluster. The file contains the join token, so only its owner can read it. `sudo cat additional_node_command.txt` shows the command:

```sh
# Example (actual command will be different)
echo -e 'FIRST_NODE: false\nJOIN_TOKEN: your-token-here\nSERVER_IP: your-server-ip' > bloom.yaml && sudo ./bloom cli bloom.yaml
```

### Version Information

```sh
./bloom version   # subcommand
./bloom --version # flag (short: -v)
./bloom -v
```

### Command Help

Show all available commands and complete configuration reference:

```sh
./bloom help
```

*Note: Help includes auto-generated documentation for all configuration fields.*

Get help for specific commands:

```sh
./bloom cleanup --help        # Remove existing cluster installation
./bloom cli --help            # Deploy cluster using configuration file
./bloom run --help            # Run exported Ansible playbook
./bloom update --help  # Update domain for existing installation
```

### Domain Management

Update the domain for an existing cluster-forge installation:

```sh
# Update with generated self-signed certificate
./bloom update \
  --new-domain new.example.com \
  --cert-option generate

# Update with provided certificate
./bloom update \
  --new-domain new.example.com \
  --cert-option provide \
  --cert-path /path/to/cert.pem \
  --key-path /path/to/key.pem

# Update with cert-manager
./bloom update \
  --new-domain new.example.com \
  --cert-option cert-manager

# Preview changes without applying (includes DNS check)
./bloom update \
  --new-domain new.example.com \
  --cert-option generate \
  --dry-run
```

**Note:** DNS records must be updated manually. The command displays required DNS changes. See [Change Domain Documentation](https://github.com/silogen/cluster-forge/blob/main/docs/operations/change-domain.md) for details.

### Playbook Export and Debugging

Export generated Ansible playbooks for inspection without execution:

```sh
# Export playbook directory (./bloom-playbook/) for inspection
./bloom cli bloom.yaml --export

# Execute exported playbook manually
sudo ./bloom run bloom-playbook/cluster-bloom.yaml
# or with system ansible-playbook:
cd bloom-playbook && ansible-playbook cluster-bloom.yaml
```

**Use Cases:**
- **Debugging**: Inspect the complete playbook before execution
- **Understanding**: See exactly what actions will be performed
- **Restricted Environments**: Export in one environment, run in another
- **Manual Control**: Review and modify playbooks before execution

**Important Notes:**
- `--export` writes a self-contained playbook directory to `./bloom-playbook/` (overwrites if exists), containing the root playbook, `bloom-vars.yaml`, `inventory.ini`, `ansible.cfg`, and the `tasks/` and `manifests/` trees
- Configuration values from your bloom.yaml are written to `bloom-vars.yaml`, which only its owner can read because it can contain tokens
- Exported playbooks work with `sudo ./bloom run bloom-playbook/cluster-bloom.yaml` or `cd bloom-playbook && ansible-playbook cluster-bloom.yaml`
- `--destroy-data` cannot be combined with `--export`
- **Existing Installations**: For existing cluster installations, run `bloom cleanup bloom.yaml` (or `bloom cli bloom.yaml --destroy-data`) before export or redeployment
- **Partial-run Resume**: Use `--preserve-existing-rke2` (also compatible with `--export`) to reconcile an existing RKE2 installation while retaining RKE2 state; disk safety checks still apply
- **Loaned Nodes with k3s**: Bloom automatically pauses conflicting k3s installs (non-destructive). Resume k3s after RKE2 testing with `systemctl start k3s-server` once RKE2 is removed via `--destroy-data`
- **Optimized Cleanup**: Skips Longhorn cleanup entirely when no Longhorn artifacts are detected (typical on `CLUSTER_SIZE: small`/`medium`); when Longhorn is present, runs a best-effort node drain (~30s timeout) with kubectl's `--force` and `--disable-eviction`, and skips volume detach wait when no volumes are attached
- **Disk Wipe Preview**: Both `bloom cleanup` and `--destroy-data` show a preview with:
  - User files listed (up to 5), or count shown if more than 5
  - `lost+found` folders automatically excluded (ext4 system folder)
  - Clear visual warnings for user data at risk
- **Premounted Disk Safety**: `CLUSTER_PREMOUNTED_DISKS` disks have bloom artifacts cleaned but their filesystem and user files are preserved
- **Combined Disk Config**: `CLUSTER_DISKS` and `CLUSTER_PREMOUNTED_DISKS` can be used simultaneously; mount indexes are allocated automatically to avoid conflicts

## Configuration

Cluster-Bloom can be configured through environment variables, command-line flags, or a configuration file.

### Configuration Variables

| Variable | Description | Default |
|----------|-------------|---------|
| ADDITIONAL_OIDC_PROVIDERS | List of additional OIDC providers for authentication (see examples below) | [] |
| ADDITIONAL_TLS_SAN_URLS | Additional TLS Subject Alternative Name URLs for Kubernetes API server certificate | [] |
| AIM_HARDWARE_FAMILY | Comma-separated AIM hardware families to install (cpu,epyc,instinct,radeon). Empty selects the [unfiltered catalog](docs/configuration-reference.md#aim_hardware_family). Example: "epyc,instinct" | "" |
| CERT_OPTION | Certificate option when USE_CERT_MANAGER is false. Choose 'existing' or 'generate'. Only required for cluster deployment; not needed with `--tags deploy_clusterforge`. | "" |
| CF_VALUES | Path to ClusterForge values file (optional). Example: "values_cf.yaml" | "" |
| CILIUM_HELM_VALUES | Extra Cilium helm values, merged recursively over bloom's own (yours win). Rendered into the `rke2-cilium` HelmChartConfig on the first node. Clearing the key does not remove the manifest already on disk — delete it manually. See [configuration reference](docs/configuration-reference.md#cilium_helm_values) | {} |
| CLUSTER_DISKS | Comma-separated list of disk devices. Example "/dev/sdb,/dev/sdc". Also skips NVME drive checks. | "" |
| CLUSTER_LISTEN_IP | Network IP specification for cluster binding. Supports exact IP ("192.168.1.100") or subnet CIDR ("192.168.1.0/24"). Overrides auto-detection for multi-homed systems. | "" |
| CLUSTER_SIZE | Size category for cluster deployment planning. Options: small, medium, large | medium |
| CLUSTER_PREMOUNTED_DISKS | Comma-separated list of absolute disk paths to use for Longhorn | "" |
| CLUSTERFORGE_RELEASE | ClusterForge release URL, tag, or branch. Use `latest` for the `main` branch, or `none` or `""` to skip ClusterForge. | `v2.7.1` |
| CONTROL_PLANE | Set to true if this node should be a control plane node | false, only applies when FIRST_NODE is false |
| DOCKERHUB_USER | DockerHub username for authenticated pulls (reduces rate limit errors). Must be set together with `DOCKERHUB_TOKEN`. | "" |
| DOCKERHUB_TOKEN | DockerHub access token for authenticated pulls. Must be set together with `DOCKERHUB_USER`. | "" |
| DISABLED_STEPS | Comma-separated list of step names to skip during deployment. Mutually exclusive with `ENABLED_STEPS`. | "" |
| ENABLED_STEPS | Comma-separated list of steps to run (everything else is skipped). Mutually exclusive with `DISABLED_STEPS`. | "" |
| DOMAIN | The domain name for the cluster (e.g., "cluster.example.com"). Required for first node. Also needed when joining as a control-plane node. | "" |
| DNS_SERVERS | Custom DNS servers for RKE2 cluster. If set, these nameservers will be written to /etc/rancher/rke2/resolv.conf instead of copying host DNS. Format as YAML list (e.g., ["8.8.8.8", "1.1.1.1"]) | [] |
| FIX_DNS | **Opt-in** to allow automatic DNS fixes. Only modifies DNS if broken and external DNS works. Creates backups and auto-rolls back on failure. | false |
| FIRST_NODE | Set to true if this is the first node in the cluster | true |
| GPU_NODE | Set to true if this node has GPUs | true |
| GPU_STACK_FAMILY | GPU family that selects the DeviceConfig driver train (`radeon` \| `instinct`). Every family uses AMD GPU Operator v1.5.1 from ClusterForge `root/values.yaml`, then `root/values_<size>.yaml`. It does not install host ROCm. | "" |
| GPU_DRIVER_SKIP_INSTALL | Leave the host GPU stack untouched by skipping driver validation, installation, and standalone AMD-SMI. | false |
| GPU_INSTALL_HOST_TOOLS | Install standalone AMD-SMI matched to the effective driver. | true |
| GPU_DRIVER_VERSION | Advanced exact `amdgpu-install` version override; must be paired with `GPU_DRIVER_BUILD`. | "" |
| GPU_DRIVER_BUILD | Advanced package build override paired with `GPU_DRIVER_VERSION`. | "" |
| JOIN_TOKEN | The token used to join additional nodes to the cluster | |
| NO_DISKS_FOR_CLUSTER | Set to true to skip disk-related operations | false |
| RKE2_VERSION | Specific RKE2 version to install (e.g., "v1.34.1+rke2r1") | "" |
| SERVER_IP | The IP address of the RKE2 server (required for additional nodes) | |
| SKIP_RANCHER_PARTITION_CHECK | Set to true to skip /var/lib/rancher partition size check | false |
| TLS_CERT | Path to TLS certificate file for ingress (required if CERT_OPTION is 'existing') | "" |
| TLS_KEY | Path to TLS private key file for ingress (required if CERT_OPTION is 'existing') | "" |
| USE_CERT_MANAGER | Use cert-manager with Let's Encrypt for automatic TLS certificates | false |
| CLUSTERFORGE_REPO | ClusterForge git repository URL for ArgoCD-based deployment | https://github.com/silogen/cluster-forge.git |
| PRELOAD_IMAGES | Comma-separated list of container images to preload | docker.io/rocm/pytorch:rocm6.4_ubuntu24.04_py3.12_pytorch_release_2.6.0,docker.io/rocm/vllm:rocm6.4.1_vllm_0.9.0.1_20250605 |
| RANCHER_DISK | Device path for dedicated `/var/lib/rancher` storage (e.g. `/dev/nvme2n1`). Primarily for GPU worker nodes with heavy workloads. Bloom formats and mounts this device automatically. Mutually exclusive with `NO_DISKS_FOR_CLUSTER`. | "" |
| RKE2_EXTRA_CONFIG | Additional RKE2 configuration in YAML format | "" |
| RKE2_INSTALLATION_URL | RKE2 installation script URL | https://get.rke2.io |

### OIDC Configuration Examples

**Basic OIDC Provider:**
```yaml
ADDITIONAL_OIDC_PROVIDERS:
  - url: "https://keycloak.example.com/realms/main"
    audiences: ["k8s"]
```

**Notes:**
- ClaimMappings use `username` and `groups` with prefix `"oidc:"`
- `url`: HTTPS URL of your OIDC provider (Keycloak, Auth0, etc.)
- `audiences`: List of client IDs from your OIDC provider
- **Default behavior**: If `ADDITIONAL_OIDC_PROVIDERS` is skipped, a default OIDC provider will be configured pointing to the internal Keycloak `airm` realm at `https://kc.{DOMAIN}/realms/airm`

For advanced configuration, multiple providers, and troubleshooting, see [docs/oidc-authentication.md](docs/oidc-authentication.md).

### DockerHub Registry Authentication

To avoid anonymous Docker Hub pull rate limits during cluster bootstrap, configure authenticated pulls by setting both credentials in `bloom.yaml`:

```yaml
DOCKERHUB_USER: "your-dockerhub-username"
DOCKERHUB_TOKEN: "your-dockerhub-access-token"
```

**How it works:**
- Bloom writes `/etc/rancher/rke2/registries.yaml` with the credentials **before** RKE2 starts, so containerd authenticates against `docker.io` from the very first image pull.
- File permissions are `0600`, owned by root.
- Both variables must be set together; setting only one fails validation.
- Use a Docker Hub Personal Access Token (not your account password).

**Leave both empty** to keep pulling anonymously.

### TLS-SAN Configuration

TLS Subject Alternative Names (SANs) allow your Kubernetes API server to be accessed via multiple domain names. Cluster-Bloom automatically configures TLS-SANs for secure remote access to your cluster.

**Note:** Wildcard domains (*.example.com) are not supported by RKE2.

**Basic Configuration:**
```yaml
DOMAIN: "example.com"
ADDITIONAL_TLS_SAN_URLS:
  - "api.example.com"
  - "kubernetes.example.com"
```

**Key Points:**
- Cluster-Bloom automatically generates `k8s.{DOMAIN}` as a default TLS-SAN
- Do not duplicate the auto-generated SAN in `ADDITIONAL_TLS_SAN_URLS`
- Valid domain names only (no wildcards)
- The configuration wizard provides real-time validation

For detailed examples, testing instructions, and common use cases, see [docs/tls-san-configuration.md](docs/tls-san-configuration.md).

### Network Configuration

**CLUSTER_LISTEN_IP** provides precise control over which network interface the Kubernetes cluster uses for communication. This is essential for systems with multiple network interfaces where automatic detection might select the wrong IP.

**Basic Configuration:**
```yaml
# Explicit IP address
CLUSTER_LISTEN_IP: "192.168.1.100"

# Or CIDR subnet (auto-selects first matching IP)
CLUSTER_LISTEN_IP: "192.168.1.0/24"
```

**When to use:**
- **Multi-homed systems**: Servers with multiple network interfaces
- **Complex networking**: VPN, Docker networks, or overlay networks present
- **Specific requirements**: When you need cluster traffic on a particular interface

**How it works:**
1. **Priority 1**: If explicit IP specified, validates it exists on system interfaces
2. **Priority 2**: If CIDR subnet specified, finds first matching IP on system
3. **Priority 3**: Falls back to default route interface (auto-detection)

**Environment variable support:**
```bash
export CLUSTER_LISTEN_IP="192.168.1.100"
sudo ./bloom cli bloom.yaml
```

**CLI flag support:**
```bash
sudo ./bloom cli bloom.yaml --cluster-listen-ip "192.168.1.100"
```

**Validation**: The system validates that specified IPs/subnets exist on target system interfaces before deployment, providing helpful error messages if not found.

### Using a Configuration File

Create a YAML configuration file (e.g., `bloom.yaml`):

```yaml
DOMAIN: "your-domain.example.com"  # Required: Your cluster domain
FIRST_NODE: true
GPU_NODE: true                     # Set to false if no GPUs
CLUSTER_DISKS: "/dev/nvme1n1"     # Disk device path for storage
CLUSTER_LISTEN_IP: "192.168.1.100" # Optional: specific IP for cluster binding
CERT_OPTION: "generate"           # Options: "generate" or "existing"
CLUSTERFORGE_RELEASE: "v2.7.1"
PRELOAD_IMAGES: ""                # Optional: comma-separated container images
```

Then run with:

```sh
sudo ./bloom cli bloom.yaml
```

### CLI Command Options

The `cli` command supports several options for different deployment scenarios:

```sh
# Standard deployment
sudo ./bloom cli bloom.yaml

# Export playbook without execution (for debugging/inspection)
./bloom cli bloom.yaml --export

# Dry run (check mode without making changes)
sudo ./bloom cli bloom.yaml --dry-run

# Run specific playbook tags only
sudo ./bloom cli bloom.yaml --tags "validate_node,prep_node"

# Two-part deployment: infrastructure first, ClusterForge separately
# Part 1 — deploy the cluster without running ClusterForge bootstrap:
#   Set CLUSTERFORGE_RELEASE: none in bloom.yaml, then:
sudo ./bloom cli bloom.yaml
# Part 2 — once all nodes have joined, run ClusterForge bootstrap:
# (cert params like CERT_OPTION/TLS_CERT/TLS_KEY are NOT required for this tag)
sudo ./bloom cli bloom.yaml --tags deploy_clusterforge

# Dangerous: Destroy existing data and start fresh
sudo ./bloom cli bloom.yaml --destroy-data
```

### Separate Playbook Execution

Run exported or custom Ansible playbooks using the containerized runtime:

```sh
# Run exported playbook
sudo ./bloom run bloom-playbook/cluster-bloom.yaml

# Run with additional variables
sudo ./bloom run bloom-playbook/cluster-bloom.yaml -e "CUSTOM_VAR=value"

# Run with configuration file for additional variables
sudo ./bloom run bloom-playbook/cluster-bloom.yaml --config additional-config.yaml

# Run with verbose output
sudo ./bloom run bloom-playbook/cluster-bloom.yaml --verbose
```

Put tokens and passwords in the `--config` file. All local users can see a value that you give with `-e` in the process list.

> **GPU nodes**: Bloom accepts only the six exact driver tuples in the
> [supported matrix](#supported-amd-gpu-drivers). Unknown, mixed, or ambiguous
> out-of-tree drivers stop deployment before repository or package changes.
> Existing host ROCm userspace is left untouched.

### Interrupted Runs

Bloom adds a temporary SSH key to `~/.ssh/authorized_keys` of the login user, and keeps the private key and the configuration values in `./ssh/`. It removes them when the run ends, also after one Ctrl+C. A second Ctrl+C during this cleanup, a `kill -9` or a crash of the node can leave these items behind:

- The temporary key in `~/.ssh/authorized_keys`, on a line that contains `bloom-ephemeral@localhost`. The next run stops with an error until you remove it.
- The private key `ssh/id_ephemeral` and its public key `ssh/id_ephemeral.pub`. The private key gives access to the login user while the line above exists.
- `ssh/ansible-vars-<random>.json`, which contains the configuration values, tokens included. Only root can read it. The next run does not remove it.

Make sure that no bloom or `ansible-playbook` process is active. Then run these commands as the login user, in the directory where you started bloom:

```sh
sed -i '/bloom-ephemeral@localhost/d' ~/.ssh/authorized_keys
sudo sh -c 'rm -f ssh/id_ephemeral ssh/id_ephemeral.pub ssh/ansible-vars-*.json'
```

Bloom also keeps a backup of the original file as `~/.ssh/authorized_keys.backup.<timestamp>` after each run.

## Installation Process

Cluster-Bloom performs the following steps during installation:

1. Checks for supported Ubuntu version
2. Installs required packages (jq, nfs-common, open-iscsi)
3. Configures firewall and networking
4. Validates or installs the AMD DKMS driver for GPU nodes
5. Prepares and installs RKE2
6. Configures storage (local-path for small/medium clusters, Longhorn for large clusters)
7. Sets up Kubernetes tools and configuration
8. Installs ClusterForge

## Dependencies

- go (1.24.0)
- cobra-cli
- jq, nfs-common, open-iscsi (installed during setup)
- kubectl and k9s (installed during setup)

## License

Apache License 2.0


<div align="center">

English | [简体中文](./README.zh-CN.md)

<img src="./packaging/assets/agentdock.png" alt="AgentDock logo" width="128" />

# AgentDock MCP

**Give AI agents secure, controlled access to every machine you operate.**

Open ChatGPT in your browser and manage multiple computers and servers from one conversation. Write code, change configuration, run commands, and deploy in the real environment where the work belongs—without consuming a dedicated Codex coding quota.

<a href="https://trendshift.io/repositories/136526?utm_source=trendshift-badge&amp;utm_medium=badge&amp;utm_campaign=badge-trendshift-136526" target="_blank" rel="noopener noreferrer"><img src="https://trendshift.io/api/badge/trendshift/repositories/136526/daily?language=Go" alt="uvwt%2Fagentdock | Trendshift" width="250" height="55"/></a>

[Documentation](https://docs.nexusdock.co/) · [Download](https://www.nexusdock.co/download/) · [Code signing policy](./docs/code-signing-policy.md) · [Community](https://qun.qq.com/universal-share/share?ac=1&authKey=Rp86bSzI7vqm87KoYlKawgsPZ440Ubhyezw6Qkgcn3JISwX3zXxsXkbS5598RrY5&busi_data=eyJncm91cENvZGUiOiIxMDgxMzM3MDE5IiwidG9rZW4iOiJ0Mlg1bUU1ZWtuZzF3SHJDT3pSaGsrOURIMlNYaXBlYllOUjNLZ1BUb1hzM2lJSTZjeVNldzU0ajl0SjRVZkx2IiwidWluIjoiMzIwMjA4ODAzMiJ9&data=W28mWvuqaLf_Fwnf0CgAJXuDs6l3A78V7AoWZnizPboCpKoQMzHzZ-UlluYo47U3tmIBHK2xIgWEVEJbTiGsPQ&svctype=4&tempid=h5_group_info)

[![CI](https://github.com/uvwt/agentdock/actions/workflows/ci.yml/badge.svg)](https://github.com/uvwt/agentdock/actions/workflows/ci.yml)
[![GitHub Release](https://img.shields.io/github/v/release/uvwt/agentdock?display_name=tag&logo=github)](https://github.com/uvwt/agentdock/releases)
[![Docker Hub](https://img.shields.io/docker/pulls/agentdockio/agentdock?logo=docker&label=Docker%20Hub)](https://hub.docker.com/r/agentdockio/agentdock)
[![GHCR](https://img.shields.io/badge/GHCR-ghcr.io%2Fuvwt%2Fagentdock-2496ED?logo=docker&logoColor=white)](https://github.com/uvwt/agentdock/pkgs/container/agentdock)
[![License](https://img.shields.io/github/license/uvwt/agentdock)](./LICENSE)

</div>

<p align="center">
  <img
    src="./docs/assets/agentdock-multi-device.png"
    alt="AgentDock: operate multiple devices from one AI conversation"
    width="800"
  />
</p>

## What is AgentDock?

AgentDock connects AI assistants to your computers and servers so they can carry out tasks on your devices.

It provides unified, secure, and controlled file, command, Git, Skill, MCP, browser automation, and task execution across local computers, remote servers, and containers. Connect multiple AgentDock instances to coordinate work across devices and finish multi-machine workflows in a single conversation.

```text
              ChatGPT / Claude / Codex
                        │
                        │ MCP (multiple instances supported)
          ┌─────────────┼─────────────┐
          ▼             ▼             ▼
   ┌───────────┐ ┌───────────┐ ┌───────────┐
   │ AgentDock │ │ AgentDock │ │ AgentDock │
   │ Local Mac │ │ LAN Host  │ │ Cloud VPS │
   └─────┬─────┘ └─────┬─────┘ └─────┬─────┘
         │             │             │
         ▼             ▼             ▼
   Files · Shell · Git  Tunnels       Proxy · Deploy
```

## What can AgentDock do?

- Manage multiple computers and servers directly from ChatGPT without repeatedly switching SSH sessions
- Write code, modify projects, run tests, and operate Git in the real local or remote environment without depending on a dedicated coding-agent quota
- Manage VPS hosts, Docker services, reverse proxies, and deployment configuration
- Operate authenticated web pages and macOS desktop applications
- Extend capabilities through Skills and dynamic MCP servers
- Persist long-running task state and continue after an interruption
- And more

## Quick start

Regular users can install AgentDock from the official package for their operating system. You do not need the source code or Go.

See [Install AgentDock](https://docs.nexusdock.co/docs/getting-started/install) for the complete instructions.

| Platform | Documentation |
| --- | --- |
| Docker | [Docker installation](https://docs.nexusdock.co/docs/getting-started/docker) |
| Linux | [Automated Linux installation](https://docs.nexusdock.co/docs/getting-started/linux) |
| Linux / VPS | [Linux server deployment](https://docs.nexusdock.co/docs/operations/linux) |
| macOS | [macOS installation](https://docs.nexusdock.co/docs/getting-started/macos) |
| Windows | [Graphical Windows installer](https://docs.nexusdock.co/docs/getting-started/windows) |

### Connect your device

On Linux or macOS command-line installations, manage the installed service with `agentdock` (run as root on Linux; on macOS CLI use `~/.local/bin/agentdock` if it is not in `PATH`): `agentdock service status` or `agentdock service restart`, `agentdock update --check` then `agentdock update`, `agentdock nexus pair --endpoint https://mcp.nexusdock.co --code '<pairing-code>'` (replace `<pairing-code>` with the one-time code from the NexusDock device page) and `agentdock nexus status`, and `agentdock tunnel status`. See [Linux and servers](https://docs.nexusdock.co/docs/operations/linux) for defaults, PATH assumptions, and fallbacks.

To change NexusDock or Cloudflare Tunnel settings without uninstalling or clearing user data, rerun the installer with `--reconfigure`. The v1.2.0 release installer does not include `--reconfigure`; it is in the current `main` script, so download it and check `--help` first. A plain rerun keeps current settings and does not ask again; reconfiguring keeps user data and needs a fresh pairing code to replace the node identity, `--nexus none` skips pairing and keeps the current identity, and `--tunnel none` disables the Tunnel. See [Linux and servers](https://docs.nexusdock.co/docs/operations/linux) and [Desktop advanced settings](https://docs.nexusdock.co/docs/operations/desktop) for step-by-step details and platform differences.

On macOS and Windows, open **Connections** in the control panel to pair your device with the official remote service. Get a pairing code from the [NexusDock devices page](https://mcp.nexusdock.co/workspace/devices), enter it, and click **Connect**. You can also choose a self-hosted service.

For local MCP or direct public access, open **Settings → Advanced connection**, or use **Advanced connection settings** on the Connections page. This is where you find the local MCP address, access credentials, and Cloudflare settings for a temporary public address or fixed domain. For Linux and Docker, follow the installation documentation to configure the connection.

## Direct MCP connection

When connecting directly, add the MCP address and Bearer Token or OAuth sign-in details to your client's MCP, Tools, or Connectors settings. Public access must keep authentication enabled. Do not include credentials in screenshots, issues, or public conversations.

AgentDock uses MCP Streamable HTTP. The exact client syntax varies; a typical local configuration looks like this:

```json
{
  "mcpServers": {
    "agentdock": {
      "url": "http://127.0.0.1:8765/mcp",
      "headers": {
        "Authorization": "Bearer <AGENTDOCK_AUTH_TOKEN>"
      }
    }
  }
}
```

## Core capabilities

- **Files and commands:** Read and write files, search code, and run commands on your devices.
- **Multi-device management:** Connect local computers, servers, and containers to complete work across devices. Pair with NexusDock for a shared entrypoint and project memory.
- **Browser and desktop automation:** Operate web pages, reuse login sessions, take screenshots, and control macOS desktop applications.
- **Extensions:** Add tools through Skills and MCP servers. Find official and community Skills in [agentdock-skills](https://github.com/uvwt/agentdock-skills).
- **Coding assistants:** Connect Codex, Claude, and other supported coding assistants to develop projects on your devices.
- **Task recovery:** Save progress and checkpoints so long-running work can continue after an interruption.

See the [documentation](https://docs.nexusdock.co/) for configuration and usage details.

## Command-line help

Subcommands accept `--help`. The current `main` CLI writes help to stdout and exits with code 0; the v1.2.0 CLI is not consistent—for example `agentdock uninstall --help` writes to stderr and exits with code 1, while `agentdock nexus --help` writes to stdout. Read the output rather than relying on the exit code, and check the flags from the binary you actually have:

```bash
agentdock --help
agentdock uninstall --help
```

Top-level service flags use a single dash (`-host`, `-port`, `-stdio`) while subcommand flags use a double dash (`--install-root`). Startup and install scripts depend on both styles, so they are not interchangeable.

Uninstall options differ by tool, version, and platform. On Linux, rerunning the installer with `--uninstall` removes the program, CLI link, and service while keeping runtime configuration, user state, and the default working directory; `--purge-config` also removes runtime configuration such as `agentdock.env`, and `--purge-data` also deletes user state and the default working directory. On macOS the command-line uninstall removes runtime configuration and logs on any uninstall, and keeps user state and the default working directory unless `--purge-data` is used. `agentdock uninstall` is an advanced command with explicit paths, and `agentdock uninstall --purge` (current `main` CLI only; not in v1.2.0) reads recorded install paths and can stop and ask for explicit flags on the standard Linux layout. Purge operations are irreversible—back up first and see the documentation. Windows and desktop apps use their in-app or system uninstaller instead of these Unix flags.

## Runtime directories

Desktop installs and direct binaries default to:

| Path | Purpose |
| --- | --- |
| `~/AgentDock` | Default working directory for relative file operations |
| `~/.agentdock` | AgentDock state, configuration, sessions, and extension data |

A standard Linux system installation uses `/etc/agentdock` for runtime configuration and keeps state and the default working directory under `/srv/agentdock` (`/srv/agentdock/.agentdock`, `/srv/agentdock/AgentDock`). See [Linux and servers](https://docs.nexusdock.co/docs/operations/linux) for defaults and custom-path flags.

Want to support the project or showcase your brand? [Contact the maintainer](mailto:t80980@gmail.com).

## Support the project

<p>If <b>AgentDock</b> helps you, please consider giving it a <b>Star</b> ⭐. Thank you for your support</p>

| WeChat | Alipay | Buy Me a Coffee |
| :---: | :---: | :---: |
| <a href="./docs/assets/donation/wechat-qr.png"><img src="./docs/assets/donation/wechat-qr.png" alt="WeChat" width="140" height="140"></a> | <a href="./docs/assets/donation/alipay-qr.png"><img src="./docs/assets/donation/alipay-qr.png" alt="Alipay" width="140" height="140"></a> | <a href="https://buymeacoffee.com/uvwt"><img src="https://cdn.buymeacoffee.com/buttons/v2/default-yellow.png" alt="Buy me a coffee" width="180"></a> |

## Related links

- [Documentation](https://docs.nexusdock.co/)
- [GitHub Releases](https://github.com/uvwt/agentdock/releases)
- [Linux Do](https://linux.do/)

## License

Apache License 2.0. See [LICENSE](./LICENSE).

## Community

[Join the QQ group (1081337019)](https://qun.qq.com/universal-share/share?ac=1&authKey=Rp86bSzI7vqm87KoYlKawgsPZ440Ubhyezw6Qkgcn3JISwX3zXxsXkbS5598RrY5&busi_data=eyJncm91cENvZGUiOiIxMDgxMzM3MDE5IiwidG9rZW4iOiJ0Mlg1bUU1ZWtuZzF3SHJDT3pSaGsrOURIMlNYaXBlYllOUjNLZ1BUb1hzM2lJSTZjeVNldzU0ajl0SjRVZkx2IiwidWluIjoiMzIwMjA4ODAzMiJ9&data=W28mWvuqaLf_Fwnf0CgAJXuDs6l3A78V7AoWZnizPboCpKoQMzHzZ-UlluYo47U3tmIBHK2xIgWEVEJbTiGsPQ&svctype=4&tempid=h5_group_info)

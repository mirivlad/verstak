<div align="center">

<img src="packaging/linux/verstak.svg" width="112" alt="Verstak logo">

# Verstak

### Keep the context of your work together — locally.

Files, notes, links, browser captures, activity and work history
in one extensible local-first workbench.

**English** · [Русский](README.ru.md)

[![Release](https://img.shields.io/github/v/release/mirivlad/verstak?include_prereleases\&label=release)](https://github.com/mirivlad/verstak/releases)
![Status](https://img.shields.io/badge/status-alpha-orange)
![Platforms](https://img.shields.io/badge/platform-Linux%20%7C%20Windows-blue)
[![License](https://img.shields.io/github/license/mirivlad/verstak)](LICENSE)
[![Угостить разработчика кофе / Buy me a coffee](https://img.shields.io/badge/Support-Buy%20me%20a%20coffee-7055a5?style=flat-square&logo=buymeacoffee&logoColor=white)](https://mirv.top/support/)

[Download](https://github.com/mirivlad/verstak/releases/latest) ·
[Documentation](https://github.com/mirivlad/verstak-docs) ·
[Report an issue](https://github.com/mirivlad/verstak/issues)

</div>

> [!WARNING]
> Verstak is currently **alpha software**. APIs, storage formats and packaging may change before the first stable release. Use a test vault and keep backups of important data.

## What is Verstak?

Verstak is a local-first workbench that keeps the context around your work in one place.

A **Deal** can represent almost anything:

* a software project;
* a client or customer;
* a server or infrastructure site;
* a device under repair;
* an article or research topic;
* a training course;
* a personal long-term project.

Normally, information about such work is scattered across directories, notes, browser tabs, task managers, password managers, terminal history and memory.

Verstak brings it together in a local **vault** that remains under your control.

No account, cloud service or sync server is required for local use.

## Verstak in use

| Overview: return to a Deal and see its recent work, captures and items that need attention. | Files: manage ordinary folders and documents inside a Deal. |
| --- | --- |
| ![Current Verstak Overview in a test vault](docs/screenshots/overview-en.png) | ![Current Verstak Deal files in a test vault](docs/screenshots/files-en.png) |

| Notes: keep Markdown notes next to the Deal they describe. | Journal: record a completed session and retain its context. |
| --- | --- |
| ![Current Verstak notes in a test vault](docs/screenshots/notes-en.png) | ![Current Verstak journal in a test vault](docs/screenshots/journal-en.png) |

## Main features

| Feature                  | Description                                                                                  |
| ------------------------ | -------------------------------------------------------------------------------------------- |
| **Deals**                | Organize files, notes and activity around durable projects, clients and other areas of work. |
| **Files**                | Browse and manage ordinary files stored inside your vault.                                   |
| **Notes**                | Create Markdown notes, overview pages and links between related information.                 |
| **Overview**             | Quickly return to recent work and see what may need attention.                               |
| **Browser Inbox**        | Send pages, links, selections and files from a browser into Verstak.                         |
| **Activity and Journal** | Journal turns background activity into reviewable work sessions without exposing a separate Activity screen. |
| **Todo**                 | Keep optional task lists inside individual Deals and across the whole vault.                 |
| **Search**               | Search across notes, files and supported plugin data; optionally limit it to the open Deal.  |
| **Trash**                | Restore deleted items or remove them permanently from one central location.                  |
| **Secrets**              | Keep credentials and access information connected to the relevant Deal.                      |
| **Templates**            | Manage repeatable Deal structures in Settings and choose one when creating a Deal.           |
| **Plugins**              | Add, replace or disable tools without turning Verstak into one rigid monolithic application. |
| **Optional sync**        | Synchronize vaults between devices using a self-hosted Verstak Server.                  |

## Download and install

Download the latest build from the
[GitHub Releases page](https://github.com/mirivlad/verstak/releases/latest).

Release packages already include the matching official plugins.

| System                            | Download                                  | Installation                                  |
| --------------------------------- | ----------------------------------------- | --------------------------------------------- |
| Debian 13 / Ubuntu 24.04 or newer | `verstak_<version>_amd64.deb`             | Install through APT.                          |
| Other x86_64 Linux distributions  | `verstak-linux-x86_64-<version>.AppImage` | Make the file executable and run it.          |
| Windows 10/11 x64                 | `verstak-windows-amd64-<version>.zip`     | Extract the archive and launch `Verstak.cmd`. |

### Debian and Ubuntu

```bash
sudo apt install ./verstak_*_amd64.deb
```

Launch Verstak from the application menu or run:

```bash
verstak
```

### AppImage

```bash
chmod +x verstak-linux-x86_64-*.AppImage
./verstak-linux-x86_64-*.AppImage
```

On a system without FUSE support:

```bash
APPIMAGE_EXTRACT_AND_RUN=1 ./verstak-linux-x86_64-*.AppImage
```

### Windows portable version

1. Download `verstak-windows-amd64-<version>.zip`.
2. Extract it to a local directory.
3. Run `Verstak.cmd`.

Do not run Verstak directly from inside the ZIP archive or from a network share.

Verstak uses the Microsoft WebView2 Runtime. It is already included with Windows 11 and most current Windows 10 installations. If Verstak does not start, install the
[Microsoft WebView2 Runtime x64](https://go.microsoft.com/fwlink/p/?LinkId=2124701).

## Background and tray mode

After the tray icon is ready, closing the main window keeps Verstak running in the system tray. One left click restores and focuses the window; a right click opens the native **Show Verstak** and **Quit** menu. **Quit** exits the application completely. If the tray cannot start, closing the window exits normally rather than leaving an unreachable process. Scheduled Todo reminders continue while the window is hidden.

### Verify a download

Each release includes a `SHA256SUMS` file.

On Linux:

```bash
sha256sum -c SHA256SUMS --ignore-missing
```

## First start

### 1. Create or open a vault

A **vault** is the root directory where Verstak stores your work.

Choose a writable local directory. For example:

```text
Documents/
└── Verstak/
```

Your files and notes remain ordinary files that can be accessed without Verstak.

### 2. Create your first Deal

Inside the vault, create a Deal for a project, client, server, device or another area of work.

For example:

```text
Home server
Customer Alpha
Verstak development
3D printer
Training course
```

### 3. Add context

Open the Deal and add the information needed to return to it later:

* notes and decisions;
* documents and source files;
* useful links;
* access information;
* journal entries;
* tasks;
* materials captured from the browser.

### 4. Return through Overview

The Overview screen shows recent changes, unfinished captures, activity and other useful entry points back into your work.

## How Verstak stores data

Verstak follows several principles:

* your vault is local and works without an account or internet connection;
* files, notes and the worklog remain readable outside the application — the
  journal is ordinary Markdown inside the Deal, one file per month
  (`<Deal>/Журнал/2026-07.md`);
* synchronization is optional and is not the source of truth;
* the user should understand where data is stored and what happens to it;
* application tools are provided by plugins rather than being permanently embedded into the core.

The desktop application loads plugins from a `plugins/` directory located beside the executable.

## Browser integration

The optional browser extension can send the following into Browser Inbox:

* the current page;
* selected text;
* a link;
* a downloaded or selected file.

Repository:

[mirivlad/verstak-browser-extension](https://github.com/mirivlad/verstak-browser-extension)

To connect the extension:

1. Open Browser Inbox settings in Verstak.
2. Copy the Receiver URL and Pairing Token.
3. Paste them into the extension settings.
4. Save the settings and send a test page.

Passive page activity tracking is disabled by default. When enabled, it sends
bounded time totals for the page you are on, with everything after `#` removed.
It does not send page titles, page contents, keystrokes or full browsing
history, and nothing at all for an excluded domain.

Recorded time turns into journal entries without being sorted by hand. A page
opened while you were working in one Deal is proposed for that Deal, the Journal
asks rather than asserts, and your answer becomes a rule about that address so
the same question is not asked again. Every rule is listed and removable, and
whether a Deal came from you, a rule or a guess is shown on each row.

## Optional synchronization

Local use does not require a server.

For synchronization between devices, deploy the optional self-hosted
[Verstak Server](https://github.com/mirivlad/verstak-server).

Synced Deals appear in the sidebar without restarting. In Notes, All notes includes Markdown files throughout the Deal's `Notes/` directory. Select a folder to list only its direct notes and create notes or subfolders there. All notes creates at the root of `Notes/`. Update the official Notes and editor plugins with the desktop client.

Each vault is connected separately. The local vault remains the primary copy of your data.

Desktop core maintains an atomic local sync snapshot under `.verstak/sync/`.
It scans when a vault opens, before a manual sync, and after debounced external
file-watcher events, so files changed in an editor or while Desktop was closed
are reconciled too. The watcher only speeds up discovery. A first connection
pulls before it publishes a local bootstrap: an empty local vault does not send
deletes, and incompatible files become visible conflicts rather than silent
overwrites. Pairing can optionally use an existing remote vault ID to restore
that scope on a new device.

The current transport supports ordinary files and folders plus workspace (Deal)
create/rename/trash/restore with a durable workspace UUID. `.verstak`, trash,
temporary files, and symlinks are excluded from ordinary file sync. UTF-8 text
remains inline only within the existing 2 MB bound; binary and larger content
is staged privately under `.verstak/sync/blobs`, uploaded through the scoped
Blob API, and represented in the operation log only by SHA-256 and size. The
download is streamed, hash/size-verified, and atomically applied. A file over
the configured server blob limit or otherwise unsupported remains a visible
unresolved warning instead of being treated as synchronized.

Pull is paginated. Desktop applies operations in increasing server sequence,
persists its cursor only after each successful operation, stops before later
pages at the first failure, and retries after restart. Blob references are
authorized per user/vault; a missing or corrupt blob likewise leaves the cursor
unchanged. The server is optional and file bytes are not end-to-end encrypted.
Operation-log retention/checkpoints and synchronization of Secrets, plugin
settings, Todo, Journal, Activity, and Browser Inbox remain future milestones.

## Build from source

### Requirements

* Go 1.24 or newer;
* Node.js 20 or newer with npm;
* Python 3;
* Git;
* ImageMagick (`magick`) to generate the branded tray and application icons;
* Wails v2 build dependencies;
* WebKitGTK development packages on Linux.

See the
[Wails installation documentation](https://wails.io/docs/gettingstarted/installation/)
for distribution-specific dependencies.

### Clone the repositories

The desktop, SDK and official plugin repositories must be cloned as sibling directories:

```text
verstak-source/
├── verstak/
├── verstak-sdk/
└── verstak-official-plugins/
```

```bash
mkdir verstak-source
cd verstak-source

git clone https://github.com/mirivlad/verstak.git
git clone https://github.com/mirivlad/verstak-sdk.git
git clone https://github.com/mirivlad/verstak-official-plugins.git
```

### Build

```bash
cd verstak-sdk
./scripts/build.sh

cd ../verstak-official-plugins
./scripts/build.sh

cd ../verstak
./scripts/install-dev-plugins.sh
./scripts/build.sh
```

The resulting application will be located at:

```bash
./build/bin/verstak-desktop
```

Run it with additional diagnostics:

```bash
./build/bin/verstak-desktop --debug
```

## Build release packages locally

These commands create local artifacts in `release/`. They do not publish a GitHub Release.

### Debian package

```bash
./scripts/package-deb.sh v0.1.0-alpha.1
```

### AppImage

```bash
./scripts/package-appimage.sh v0.1.0-alpha.1
```

### Windows portable ZIP

The Windows archive can be cross-compiled on Linux using MinGW:

```bash
sudo apt install gcc-mingw-w64-x86-64 zip
./scripts/package-windows-portable.sh v0.1.0-alpha.1
```

## Project repositories

| Repository                                                                         | Purpose                                                |
| ---------------------------------------------------------------------------------- | ------------------------------------------------------ |
| [verstak](https://github.com/mirivlad/verstak)                                     | Desktop application, core platform and UI shell        |
| [verstak-official-plugins](https://github.com/mirivlad/verstak-official-plugins)   | Official Files, Notes, Journal, Todo and other plugins |
| [verstak-sdk](https://github.com/mirivlad/verstak-sdk)                             | TypeScript SDK, schemas and plugin contracts           |
| [verstak-browser-extension](https://github.com/mirivlad/verstak-browser-extension) | Browser capture and optional activity integration      |
| [verstak-server](https://github.com/mirivlad/verstak-server)             | Optional self-hosted synchronization server            |
| [verstak-docs](https://github.com/mirivlad/verstak-docs)                           | Product and platform architecture documentation        |

Compatible components should be built from the same release line.

## Development status

Verstak is under active development.

The current alpha is intended for testing, feedback and experimentation. Backward compatibility is not guaranteed until the first stable release.

Bug reports and feature discussions are welcome in
[GitHub Issues](https://github.com/mirivlad/verstak/issues).

## License

Copyright © 2026 Verstak contributors.

Verstak is licensed under the
[GNU Affero General Public License v3.0 or later](LICENSE).

## Поддержать разработчика / Support development

Если проект оказался полезен, вы можете добровольно поддержать его развитие. / If this project is useful to you, you can voluntarily support its development.

[Страница поддержки / Support page](https://mirv.top/support/)

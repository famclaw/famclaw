# macOS (developers only)

FamClaw's supported end-user platform is the Raspberry Pi SD image
(`docs/HARDWARE.md`). macOS binaries are built and released, but they are
**developer-only**: they are ad-hoc-signed and **not notarized by Apple**.

**Project decision (#214):** the project does not hold — and does not plan to
purchase — an Apple Developer ID, so notarization is not on the roadmap. The
double-click / browser-download install path therefore does not exist for
macOS. If a non-technical family member needs FamClaw, flash the RPi image;
on a Mac, FamClaw is for developers who live in a terminal.

## Why Gatekeeper blocks a browser download

A browser adds the `com.apple.quarantine` extended attribute to everything it
downloads. macOS then refuses to run an un-notarized quarantined binary with
"cannot be opened because the developer cannot be verified". A `curl` (or
`scp`, or `git`) download does **not** set that attribute, which is why the
terminal path below works without any Gatekeeper workaround.

`scripts/update.sh` never goes through the browser path (checksum-verified
`curl` + atomic rename), so the updater is unaffected.

## Install from the terminal (supported path)

One command, from any clone of this repo or from the release asset of the
same name:

```sh
bash scripts/install-macos-dev.sh
```

The script detects Apple Silicon vs Intel, downloads the matching darwin
build, verifies it against the release `checksums.txt`, clears any quarantine
attribute, ad-hoc re-signs the binary locally, installs it under
`~/.local/bin`, and prints the version it installed. Set `FAMCLAW_VERSION` to
pin a specific tag; set `FAMCLAW_BIN` to choose the install path.

Then, in the directory where you want your data:

```sh
mkdir -p ~/famclaw && cd ~/famclaw
touch config.yaml        # start empty — the web wizard fills it in
~/.local/bin/famclaw --config config.yaml
```

Open `http://localhost:8080` and complete the setup wizard.

## Install by hand

```sh
# Apple Silicon (Intel Macs: famclaw-darwin-amd64)
cd ~/Downloads
curl -fsSLO https://github.com/famclaw/famclaw/releases/latest/download/famclaw-darwin-arm64.tar.xz
curl -fsSLO https://github.com/famclaw/famclaw/releases/latest/download/checksums.txt
shasum -a 256 -c <(grep 'famclaw-darwin-arm64\.tar\.xz$' checksums.txt)
tar -xJf famclaw-darwin-arm64.tar.xz
xattr -c famclaw                 # drop any quarantine attribute (see below)
codesign -f -s - famclaw         # re-apply a valid local ad-hoc signature
mkdir -p ~/.local/bin
mv famclaw ~/.local/bin/famclaw
~/.local/bin/famclaw --version   # prints a version, exits 0 — not 137
```

Add `~/.local/bin` to your `PATH`, or use the full path.

## What the two security commands do

- `xattr -c famclaw` clears the file's extended attributes — including
  `com.apple.quarantine`. You need it only when the file (or the tarball it
  came from) was fetched by a **browser**; a `curl` download carries no
  quarantine attribute and the command is a harmless no-op.
- `codesign -f -s - famclaw` replaces the shipped ad-hoc signature with a
  fresh local one. Apple Silicon refuses to run any binary whose code does
  not match its signature, and a plain `cp` onto an existing binary (or any
  partial in-place modification) breaks the signature — the process is then
  killed with `Killed: 9` (exit 137). Re-signing after any manual copy or
  rename restores a valid signature. The official updater and installers use
  atomic renames for exactly this reason; prefer them (`scripts/update.sh`).

## Already seeing `Killed: 9`?

If you copied or replaced the binary in place and it now dies instantly:

```sh
codesign -f -s - "$(command -v famclaw || echo ~/.local/bin/famclaw)"
```

If it still dies, probe per the exit-137 section of
`docs/TROUBLESHOOTING.md`.

## Running as a service (optional, developers)

`make install-launchd` installs a launchd agent from a source checkout (see
the Makefile); `scripts/update.sh` finds and restarts it on upgrades.

The updater supports two launchd domains: a **system LaunchDaemon**
(`/Library/LaunchDaemons/com.famclaw.famclaw.plist`, what headless installs
use — service control there needs `sudo`) and a **per-user LaunchAgent**
(`~/Library/LaunchAgents/…`, needs an active console login session). It
detects which one owns the label from the plist location instead of
assuming the user agent; over plain SSH on a headless Mac the `gui/<uid>`
domain is inaccessible and `bootstrap` fails with error 125.

## Dry-running an update before touching the live service

Run these in order; steps 1–3 change nothing on the machine.

1. **Regression tests** (no network, no root, no service contact):

   ```sh
   ./scripts/test-update-sh.sh
   ```

   Covers both historical defects: the BSD `sha256sum` checksum gate
   (falls back to `shasum -a 256 -c`) and launchd domain detection
   (system daemon vs. user agent, error-125 propagation, missing-plist
   guidance).

2. **Checksum gate only** — fetch the latest artifact and verify it the way
   the updater does, including a tampered-hash negative case:

   ```sh
   TMP=$(mktemp -d)
   curl -fsSL https://github.com/famclaw/famclaw/releases/latest/download/famclaw-darwin-arm64.tar.xz -o "$TMP/artifact.tar.xz"
   curl -fsSL https://github.com/famclaw/famclaw/releases/latest/download/checksums.txt -o "$TMP/checksums.txt"
   ( cd "$TMP" && awk -v f=famclaw-darwin-arm64.tar.xz '$NF == f' checksums.txt | shasum -a 256 -c )   # expect: OK
   ( cd "$TMP" && awk -v f=famclaw-darwin-arm64.tar.xz '$NF == f' checksums.txt | sed 's/^[0-9a-fA-F]\{8\}/00000000/' | shasum -a 256 -c )   # expect: FAILED
   rm -rf "$TMP"
   ```

   Use `sha256sum -c` instead of `shasum` only if `sha256sum --version`
   reports coreutils (GNU/uutils); macOS's BSD `/sbin/sha256sum` rejects `-c`.

3. **Read-only domain inspection** — confirm which domain owns the service
   before running the updater:

   ```sh
   ls -l /Library/LaunchDaemons/com.famclaw.famclaw.plist ~/Library/LaunchAgents/com.famclaw.famclaw.plist 2>&1
   sudo launchctl print system/com.famclaw.famclaw 2>&1 | head -5
   launchctl print "gui/$(id -u)/com.famclaw.famclaw" 2>&1 | head -5
   ```

   A `Could not find service` from the gui domain over SSH on a headless Mac
   is expected — that is exactly the error-125 trap the updater now avoids.

4. **Full dry run (operator discretion — this restarts the service)** — point
   the updater at a scratch binary copy so the live install is untouched,
   with a short startup timeout:

   ```sh
   mkdir -p "$HOME/.famclaw-dryrun"
   cp /usr/local/bin/famclaw "$HOME/.famclaw-dryrun/famclaw"   # or: sudo cp ...
   FAMCLAW_BIN="$HOME/.famclaw-dryrun/famclaw" TIMEOUT=10 ./scripts/update.sh
   "$HOME/.famclaw-dryrun/famclaw" --version
   ```

   Note: the launchd restart step still targets the real service label (the
   plist's `ProgramArguments` path is whatever was installed), so run this
   when a brief service restart is acceptable. If the start fails, the
   updater prints an actionable restart hint and exits 1 instead of
   aborting silently.

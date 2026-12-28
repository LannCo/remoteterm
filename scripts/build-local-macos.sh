#!/bin/bash
#
# build-local-macos.sh — standalone local build of RemoteTerm for macOS arm64.
#
# Local mirror of .github/workflows/build-macos.yml — keep the two in sync
# (this script reads its pinned versions from the repo files, so version bumps
# propagate automatically; only structural workflow changes need mirroring).
# Toolchains are vendored INSIDE the repo (golang-<ver>/, zig-<ver>/ — both
# gitignored), so this script needs no Homebrew and no system Go/Zig.
# Node + npm must exist (any recent version works).
#
# Usage:
#   build-local-macos.sh            # pull latest, then build
#   build-local-macos.sh --no-pull  # build without pulling
#   build-local-macos.sh --install  # build, then install to /Applications and relaunch
#   build-local-macos.sh --sign     # sign with the Developer ID Application identity in the login keychain
#
# --install quits the running RemoteTerm before replacing it. Run it from
# Terminal.app, NOT from inside RemoteTerm — quitting the app kills this
# script's shell, aborting the install mid-way. The script refuses to run
# --install from inside RemoteTerm for exactly that reason.
#
# --sign selects the Developer ID Application identity already in the login
# keychain (export CSC_NAME) and signs the app, helper bundle, and wsh
# binaries. Set NOTARY_PROFILE=<name> (created with `xcrun notarytool
# store-credentials <name>`) to also notarize and staple; without it the local
# build is signed only. Locally built dmgs carry no quarantine flag, so
# signing alone is enough for Gatekeeper and the macOS Local Network grant.
# Without --sign the build stays ad-hoc (CSC_IDENTITY_AUTO_DISCOVERY=false),
# even when a Developer ID certificate is present in the keychain.
#
# Artifacts: ~/projects/remoteterm/make/*.dmg and make/*.zip (ad-hoc signed
# unless --sign is passed; locally built dmgs carry no quarantine flag, so no
# Gatekeeper prompt).

set -euo pipefail

REPO_URL="https://github.com/LannCo/remoteterm"
REPO_DIR="$HOME/projects/remoteterm"

# Fallback pins, used only if the repo files cannot be parsed. The live pins
# are read from the repo on every run, so upstream version bumps need no edit
# here.
GO_VERSION="1.26.2"
GO_SHA256="32af1522bf3e3ff3975864780a429cc0b41d190ec7bf90faa661d6d64566e7af"
ZIG_DIR="zig-0.14.0"

log() { printf '\n==> %s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

DO_PULL=1
DO_INSTALL=0
DO_SIGN=0
while [ $# -gt 0 ]; do
    case "$1" in
        --no-pull) DO_PULL=0 ;;
        --install) DO_INSTALL=1 ;;
        --sign) DO_SIGN=1 ;;
        *) die "unknown argument: $1 (supported: --no-pull, --install, --sign)" ;;
    esac
    shift
done

if [ "$DO_INSTALL" -eq 1 ] && [ -n "${REMOTETERM_JWT:-${WAVETERM_JWT:-}}" ]; then
    die "--install was requested from inside RemoteTerm: quitting the app would kill this script mid-install. Run it from Terminal.app instead."
fi

# --- repo ----------------------------------------------------------------
if [ ! -d "$REPO_DIR/.git" ]; then
    log "cloning $REPO_URL"
    git clone --depth 50 "$REPO_URL" "$REPO_DIR" || die "clone failed"
fi
cd "$REPO_DIR"

if [ "$DO_PULL" -eq 1 ]; then
    log "pulling latest main"
    git pull --ff-only || die "git pull failed (local divergence?). fix manually, or run with --no-pull"
fi

# --- read pinned toolchain versions from the repo ------------------------
v="$(grep -m1 -E 'GO_VERSION: "' Taskfile.yml | cut -d'"' -f2 || true)"
if [ -n "$v" ]; then GO_VERSION="$v"; fi
v="$(grep -m1 'GO_DARWIN_ARM64_SHA256:' .github/workflows/build-macos.yml | cut -d'"' -f2 || true)"
if [ -n "$v" ]; then GO_SHA256="$v"; fi
v="$(grep -m1 -E 'ZIG_DIR: "' Taskfile.yml | cut -d'"' -f2 || true)"
if [ -n "$v" ]; then ZIG_DIR="$v"; fi
ZIG_VERSION="${ZIG_DIR#zig-}"
log "pins: go=$GO_VERSION zig=$ZIG_VERSION"

# --- go: vendored at the repo root, checksum-verified --------------------
GO_DIR="$REPO_DIR/golang-$GO_VERSION"
GO_OK=0
if [ -x "$GO_DIR/bin/go" ]; then
    if "$GO_DIR/bin/go" version 2>/dev/null | grep -q "go$GO_VERSION"; then
        GO_OK=1
    fi
fi
if [ "$GO_OK" -eq 1 ]; then
    log "go $GO_VERSION already present"
else
    log "installing go $GO_VERSION (checksum-verified)"
    rm -rf "$GO_DIR"
    curl -fSL --retry 3 -o /tmp/go-darwin-arm64.tar.gz \
        "https://go.dev/dl/go$GO_VERSION.darwin-arm64.tar.gz" || die "go download failed"
    printf '%s  %s\n' "$GO_SHA256" "/tmp/go-darwin-arm64.tar.gz" | shasum -a 256 -c - \
        || die "go checksum mismatch — delete /tmp/go-darwin-arm64.tar.gz and retry"
    tar -xzf /tmp/go-darwin-arm64.tar.gz -C "$REPO_DIR"
    mv "$REPO_DIR/go" "$GO_DIR"
    printf 'module golang\n' > "$GO_DIR/go.mod"
    rm -f /tmp/go-darwin-arm64.tar.gz
fi

# --- zig: vendored at the repo root --------------------------------------
ZIG_DIR_PATH="$REPO_DIR/$ZIG_DIR"
ZIG_OK=0
if [ -x "$ZIG_DIR_PATH/zig" ]; then
    if "$ZIG_DIR_PATH/zig" version 2>/dev/null | grep -q "$ZIG_VERSION"; then
        ZIG_OK=1
    fi
fi
if [ "$ZIG_OK" -eq 1 ]; then
    log "zig $ZIG_VERSION already present"
else
    log "installing zig $ZIG_VERSION"
    rm -rf "$ZIG_DIR_PATH"
    curl -fSL --retry 3 \
        "https://ziglang.org/download/$ZIG_VERSION/zig-macos-aarch64-$ZIG_VERSION.tar.xz" \
        | tar -xJf - -C "$REPO_DIR"
    mv "$REPO_DIR/zig-macos-aarch64-$ZIG_VERSION" "$ZIG_DIR_PATH"
fi

# --- npm deps: only when the lockfile changed ----------------------------
STAMP="$REPO_DIR/node_modules/.remoteterm-build-stamp"
NEED_NPM=1
if [ -d "$REPO_DIR/node_modules" ] && [ -f "$STAMP" ]; then
    if [ ! "$REPO_DIR/package-lock.json" -nt "$STAMP" ]; then
        NEED_NPM=0
    fi
fi
if [ "$NEED_NPM" -eq 1 ]; then
    log "installing npm dependencies"
    npm ci --no-audit --no-fund || die "npm ci failed (transient download errors: just rerun)"
    touch "$STAMP"
else
    log "npm dependencies up to date"
fi

# --- signing -------------------------------------------------------------
if [ "$DO_SIGN" -eq 1 ]; then
    IDENTITY_FULL="$(security find-identity -v -p codesigning 2>/dev/null | grep 'Developer ID Application' | head -1 | sed -E 's/.*"(.*)".*/\1/' || true)"
    [ -n "$IDENTITY_FULL" ] || die "no Developer ID Application identity in the login keychain (import the certificate/.p12 first)"
    CSC_NAME="${IDENTITY_FULL#Developer ID Application: }"
    export CSC_NAME
    log "signing identity: $IDENTITY_FULL"
    if [ -n "${NOTARY_PROFILE:-}" ]; then
        export APPLE_KEYCHAIN=login.keychain
        export APPLE_KEYCHAIN_PROFILE="$NOTARY_PROFILE"
        log "notarizing with keychain profile: $NOTARY_PROFILE"
    fi
else
    export CSC_IDENTITY_AUTO_DISCOVERY=false
fi

# --- build + package (same invocation as CI) -----------------------------
# Clear make/ (pure output — nothing's up-to-date check depends on it) so old
# artifacts don't accumulate across versions. dist/ is NOT cleared: the
# backend/scaffold up-to-date checks depend on it, and task package no longer
# runs clean for exactly that reason (see the comment on the package task in
# Taskfile.yml).
log "packaging arm64 dmg + zip"
rm -rf "$REPO_DIR/make"
USE_SYSTEM_FPM=true ./node_modules/.bin/task package MAC_ARCHS=arm64 -- --mac dmg zip --arm64

# --- artifacts -----------------------------------------------------------
log "done. artifacts:"
ls -lh "$REPO_DIR"/make/*.dmg "$REPO_DIR"/make/*.zip 2>/dev/null || true

# --- optional: install + relaunch ----------------------------------------
if [ "$DO_INSTALL" -eq 1 ]; then
    log "installing to /Applications"
    DMG="$(ls -t "$REPO_DIR"/make/RemoteTerm-darwin-arm64-*.dmg | head -1)"
    [ -n "$DMG" ] || die "no dmg found in $REPO_DIR/make"
    osascript -e 'quit app "RemoteTerm"' 2>/dev/null || true
    sleep 2
    MOUNT="$(hdiutil attach -nobrowse "$DMG" | awk -F'\t' '/Volumes/{print $3; exit}')"
    [ -d "$MOUNT/RemoteTerm.app" ] || die "could not mount $DMG (mounted at: ${MOUNT:-unknown})"
    rm -rf /Applications/RemoteTerm.app
    cp -R "$MOUNT/RemoteTerm.app" /Applications/
    hdiutil detach "$MOUNT" -quiet || true
    open -a RemoteTerm
    log "installed and relaunched"
fi
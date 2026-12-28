// Copyright 2026, Command Line Inc.
// SPDX-License-Identifier: Apache-2.0
//
// Stage the remotetermsrv binary as a proper macOS helper-app bundle
// ("RemoteTerm Helper (server).app") inside the packaged app.
//
// Why: macOS 15+ gates connections to on-link (local network) hosts behind a
// per-app permission. The gate attributes traffic by code identity; a bare
// Go binary in app.asar.unpacked has no bundle identity (nehelper logs
// "bundle_id: (null)" and blocks silently, with no prompt). Wrapping the
// binary in a bundle with its own CFBundleIdentifier and
// NSLocalNetworkUsageDescription gives the gate something to attribute,
// prompt for, and persist.
//
// usage (called from electron-builder afterPack):
//   stageServerHelper(context, archName)  // archName: "arm64" | "x64"
//
// Signing: this hook runs during afterPack, before electron-builder imports
// CSC_LINK into its temporary keychain. When a Developer ID identity is
// already present in the keychain (local signed builds), the helper bundle
// and the darwin wsh binaries are signed with it (hardened runtime + secure
// timestamp). Otherwise they are signed ad-hoc with --timestamp=none, and
// electron-builder's own signing pass re-signs the helper bundle and wsh
// binaries with the real identity after importing CSC_LINK.

const fs = require("fs");
const path = require("path");
const { execFileSync } = require("child_process");

const HelperBundleName = "RemoteTerm Helper (server).app";
const HelperIdentifier = "dev.remoteterm.app.server";

// electron-builder's CSC_NAME is the certificate common name without the
// "Developer ID Application: " prefix (electron-builder rejects the prefix).
// codesign needs the full identity name, so resolve it from the keychain when
// available.
function pickIdentity(findIdentityOutput, cscName) {
    const name = (cscName || "").trim();
    if (!name) {
        return null;
    }
    for (const line of findIdentityOutput.split("\n")) {
        const match = line.match(/"([^"]+)"/);
        if (!match) {
            continue;
        }
        const fullName = match[1];
        if (fullName.startsWith("Developer ID Application:") && fullName.includes(name)) {
            return fullName;
        }
    }
    return null;
}

function resolveSigningIdentity() {
    const cscName = (process.env.CSC_NAME || "").trim();
    if (!cscName) {
        return "-";
    }
    let output;
    try {
        output = execFileSync("security", ["find-identity", "-v", "-p", "codesigning"], { encoding: "utf8" });
    } catch {
        return "-";
    }
    return pickIdentity(output, cscName) || "-";
}

function codesignArgs(identity, extraArgs = []) {
    if (identity === "-") {
        return ["--force", "--sign", "-", "--timestamp=none", ...extraArgs];
    }
    return ["--force", "--sign", identity, "--options", "runtime", "--timestamp", ...extraArgs];
}

function isMachO(filePath) {
    const header = Buffer.alloc(4);
    const fd = fs.openSync(filePath, "r");
    try {
        if (fs.readSync(fd, header, 0, 4, 0) < 4) {
            return false;
        }
    } finally {
        fs.closeSync(fd);
    }
    return header.readUInt32LE(0) === 0xfeedfacf;
}

function stageServerHelper(context, archName) {
    const appDir = path.join(context.appOutDir, `${context.packager.appInfo.productFilename}.app`);
    const srcBin = path.join(
        appDir,
        "Contents",
        "Resources",
        "app.asar.unpacked",
        "dist",
        "bin",
        `remotetermsrv.${archName}`
    );
    if (!fs.existsSync(srcBin)) {
        throw new Error(`stage-server-helper: ${srcBin} is missing; the backend build did not produce it`);
    }

    const bundleDir = path.join(appDir, "Contents", "Frameworks", HelperBundleName);
    const macOsDir = path.join(bundleDir, "Contents", "MacOS");
    fs.mkdirSync(macOsDir, { recursive: true });

    const dstBin = path.join(macOsDir, "remotetermsrv");
    fs.copyFileSync(srcBin, dstBin);
    fs.chmodSync(dstBin, 0o755);

    const plistTemplate = path.join(__dirname, "server-helper-Info.plist");
    const plist = fs.readFileSync(plistTemplate, "utf8").replaceAll("@VERSION@", context.packager.appInfo.version);
    fs.writeFileSync(path.join(bundleDir, "Contents", "Info.plist"), plist);

    // Ad-hoc signing gives the helper a stable code identity so LaunchServices
    // resolves it to the bundle. When a real identity is already in the
    // keychain (local signed builds), use it with hardened runtime + secure
    // timestamp; otherwise fall back to ad-hoc — electron-builder's signing
    // pass re-signs the helper bundle and wsh binaries with the real identity
    // after importing CSC_LINK.
    const identity = resolveSigningIdentity();
    execFileSync("codesign", codesignArgs(identity, [bundleDir]), { stdio: "inherit" });
    // The bare fallback binary (dev/unpackaged runs) also gets a stable
    // identifier so even bundle-less runs carry a resolvable code identity.
    execFileSync("codesign", codesignArgs(identity, ["--identifier", HelperIdentifier, srcBin]), {
        stdio: "inherit",
    });

    // The darwin wsh binaries ship in app.asar.unpacked/dist/bin and are
    // Mach-O executables; they must carry a valid signature for notarization.
    // Non-darwin binaries (linux/windows) are not Mach-O and are skipped.
    const binDir = path.join(appDir, "Contents", "Resources", "app.asar.unpacked", "dist", "bin");
    for (const name of fs.readdirSync(binDir)) {
        if (!name.startsWith("wsh")) {
            continue;
        }
        const filePath = path.join(binDir, name);
        if (!isMachO(filePath)) {
            continue;
        }
        execFileSync("codesign", codesignArgs(identity, [filePath]), { stdio: "inherit" });
    }

    console.log(`stage-server-helper: staged ${bundleDir} (identity=${identity})`);
}

module.exports = {
    stageServerHelper,
    HelperBundleName,
    HelperIdentifier,
    pickIdentity,
    resolveSigningIdentity,
    codesignArgs,
    isMachO,
};
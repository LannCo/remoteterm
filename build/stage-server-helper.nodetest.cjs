// Copyright 2026, Command Line Inc.
// SPDX-License-Identifier: Apache-2.0

// Run with: node --test build/stage-server-helper.nodetest.cjs
// (not named *.test.* so vitest does not try to collect it)

const test = require("node:test");
const assert = require("node:assert");
const fs = require("fs");
const os = require("os");
const path = require("path");
const { pickIdentity, codesignArgs, isMachO } = require("./stage-server-helper.cjs");

test("pickIdentity matches the Developer ID Application identity by common name", () => {
    const output = [
        "  1) 0123456789ABCDEF \"Developer ID Application: Jeremy Lam (TEAMID)\"",
        "  2) FEDCBA9876543210 \"Apple Development: Jeremy Lam (TEAMID)\"",
        "  2 valid identities found",
    ].join("\n");
    assert.strictEqual(pickIdentity(output, "Jeremy Lam (TEAMID)"), "Developer ID Application: Jeremy Lam (TEAMID)");
});

test("pickIdentity accepts a full identity name and ignores non-Developer-ID identities", () => {
    const output = "  1) ABC \"Apple Development: Jeremy Lam (TEAMID)\"";
    assert.strictEqual(pickIdentity(output, "Developer ID Application: Jeremy Lam (TEAMID)"), null);
    assert.strictEqual(pickIdentity("  0 valid identities found", "Jeremy Lam (TEAMID)"), null);
    assert.strictEqual(pickIdentity(output, ""), null);
});

test("codesignArgs uses hardened runtime and a secure timestamp for a real identity", () => {
    const args = codesignArgs("Developer ID Application: Jeremy Lam (TEAMID)", ["--identifier", "dev.remoteterm.app.server"]);
    assert.deepStrictEqual(args.slice(0, 4), ["--force", "--sign", "Developer ID Application: Jeremy Lam (TEAMID)", "--options"]);
    assert.ok(args.includes("runtime"));
    assert.ok(args.includes("--timestamp"));
    assert.ok(!args.includes("--timestamp=none"));
});

test("codesignArgs keeps the ad-hoc flags unchanged", () => {
    assert.deepStrictEqual(codesignArgs("-"), ["--force", "--sign", "-", "--timestamp=none"]);
    assert.deepStrictEqual(codesignArgs("-", ["--identifier", "dev.remoteterm.app.server"]), [
        "--force",
        "--sign",
        "-",
        "--timestamp=none",
        "--identifier",
        "dev.remoteterm.app.server",
    ]);
});

test("isMachO detects Mach-O headers and skips non-Mach-O files", () => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), "stage-server-helper-"));
    try {
        const macho = path.join(dir, "wsh-darwin.arm64");
        const header = Buffer.alloc(32);
        header.writeUInt32LE(0xfeedfacf, 0);
        header.writeUInt32LE(0x0100000c, 4);
        fs.writeFileSync(macho, header);
        const linux = path.join(dir, "wsh-linux.arm64");
        fs.writeFileSync(linux, Buffer.from("ELF-not-macho"));
        assert.strictEqual(isMachO(macho), true);
        assert.strictEqual(isMachO(linux), false);
    } finally {
        fs.rmSync(dir, { recursive: true, force: true });
    }
});

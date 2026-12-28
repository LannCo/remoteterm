// Copyright 2026, Command Line Inc.
// SPDX-License-Identifier: Apache-2.0

import * as fs from "fs";
import { createRequire } from "module";
import * as path from "path";
import { describe, expect, it } from "vitest";

const RepoRoot = process.cwd();

function taskBlock(taskfile: string, taskName: string): string {
    const start = taskfile.indexOf(`\n    ${taskName}:\n`);
    if (start < 0) {
        return "";
    }
    const rest = taskfile.slice(start + 1);
    const next = rest.slice(1).search(/\n    [a-z][^\n]*:\n/);
    return next < 0 ? rest : rest.slice(0, next + 1);
}

describe("tsunami SDK packaging", () => {
    it("ships dist/tsunamisdk as an extra resource and keeps it out of the asar", () => {
        const require = createRequire(import.meta.url);
        process.env.REMOTETERM_CONFIG_TEST = "1";
        const config = require(path.join(RepoRoot, "electron-builder.config.cjs"));
        delete process.env.REMOTETERM_CONFIG_TEST;
        expect(config.extraResources).toContainEqual({ from: "dist/tsunamisdk", to: "tsunamisdk" });
        const distEntry = config.files.find((entry: any) => entry?.from === "./dist");
        expect(distEntry.filter).toContain("!tsunamisdk/**/*");
    });

    it("builds the SDK bundle wherever the scaffold is built", () => {
        const taskfile = fs.readFileSync(path.join(RepoRoot, "Taskfile.yml"), "utf8");
        expect(taskBlock(taskfile, "build:tsunamisdk")).toContain("sdkbundle");
        for (const name of ["electron:dev", "package"]) {
            const block = taskBlock(taskfile, name);
            expect(block).toContain("- build:tsunamiscaffold");
            expect(block).toContain("- build:tsunamisdk");
        }
    });

    it("enables hardened runtime and notarizes only when credentials are present", () => {
        const require = createRequire(import.meta.url);
        const configPath = path.join(RepoRoot, "electron-builder.config.cjs");
        const envKeys = [
            "APPLE_API_KEY",
            "APPLE_API_KEY_ID",
            "APPLE_API_ISSUER",
            "APPLE_KEYCHAIN_PROFILE",
            "APPLE_ID",
            "APPLE_APP_SPECIFIC_PASSWORD",
        ];
        const saved: Record<string, string | undefined> = {};
        for (const key of envKeys) {
            saved[key] = process.env[key];
            delete process.env[key];
        }
        const loadConfig = () => {
            delete require.cache[require.resolve(configPath)];
            return require(configPath);
        };
        process.env.REMOTETERM_CONFIG_TEST = "1";
        try {
            const adhoc = loadConfig();
            expect(adhoc.mac.hardenedRuntime).toBe(true);
            expect(adhoc.mac.notarize).toBe(false);

            process.env.APPLE_API_KEY = "/tmp/AuthKey.p8";
            process.env.APPLE_API_KEY_ID = "KEYID";
            process.env.APPLE_API_ISSUER = "ISSUER";
            expect(loadConfig().mac.notarize).toBe(true);

            delete process.env.APPLE_API_KEY;
            delete process.env.APPLE_API_KEY_ID;
            delete process.env.APPLE_API_ISSUER;
            process.env.APPLE_KEYCHAIN_PROFILE = "remoteterm-notary";
            expect(loadConfig().mac.notarize).toBe(true);
        } finally {
            delete process.env.REMOTETERM_CONFIG_TEST;
            for (const key of envKeys) {
                if (saved[key] === undefined) {
                    delete process.env[key];
                } else {
                    process.env[key] = saved[key];
                }
            }
            delete require.cache[require.resolve(configPath)];
        }
    });
});

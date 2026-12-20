#!/usr/bin/env node
// Fails unless `npm pack` would ship exactly: the launcher, the four binaries (executable), docs and package.json,
// and the package declares no install-time scripts. Run scripts/stage-npm.sh first.
"use strict";

const { execFileSync } = require("node:child_process");
const path = require("node:path");

const root = path.join(__dirname, "..");
const pkg = require(path.join(root, "package.json"));

const expected = [
  "LICENSE",
  "README.md",
  "THIRD_PARTY.md",
  "npm/satmux-flight.js",
  "npm/vendor/darwin-amd64/satmux-flight",
  "npm/vendor/darwin-arm64/satmux-flight",
  "npm/vendor/linux-amd64/satmux-flight",
  "npm/vendor/linux-arm64/satmux-flight",
  "package.json",
];

const problems = [];
const out = execFileSync("npm", ["pack", "--dry-run", "--json", "--ignore-scripts"], { cwd: root, encoding: "utf8" });
const files = JSON.parse(out)[0].files;
const got = files.map((f) => f.path).sort();
for (const f of expected) if (!got.includes(f)) problems.push(`missing from package: ${f}`);
for (const f of got) if (!expected.includes(f)) problems.push(`unexpected in package: ${f}`);
for (const f of files) {
  const exec = f.path === "npm/satmux-flight.js" || f.path.startsWith("npm/vendor/");
  if (exec && (f.mode & 0o111) === 0) problems.push(`not executable: ${f.path}`);
}

for (const hook of ["preinstall", "install", "postinstall", "prepare", "prepublish", "prepublishOnly", "prepack", "postpack"]) {
  if (pkg.scripts && pkg.scripts[hook]) problems.push(`package.json has a ${hook} script`);
}
if (!pkg.bin || pkg.bin["satmux-flight"] !== "npm/satmux-flight.js") problems.push("bin.satmux-flight must be npm/satmux-flight.js");
if (Object.keys(pkg.bin || {}).length !== 1) problems.push("only the satmux-flight bin is allowed (no satmux alias: voska/satmux owns that name)");
if (pkg.dependencies && Object.keys(pkg.dependencies).length) problems.push("package must have no dependencies");

if (problems.length) {
  console.error(problems.join("\n"));
  process.exit(1);
}
console.log(`npm pack file list ok (${got.length} files)`);

#!/usr/bin/env node
// Launcher for the satmux-flight binary that ships inside this package. It runs no code at install time.
"use strict";

const { spawn } = require("node:child_process");
const fs = require("node:fs");
const path = require("node:path");

const platforms = { darwin: "darwin", linux: "linux" };
const arches = { x64: "amd64", arm64: "arm64" };

function binaryPath(platform = process.platform, arch = process.arch, root = __dirname) {
  const os = platforms[platform];
  const cpu = arches[arch];
  if (!os || !cpu) {
    throw new Error(
      `satmux-flight has no build for ${platform}/${arch}. It supports macOS and Linux on x64 and arm64.`
    );
  }
  return path.join(root, "vendor", `${os}-${cpu}`, "satmux-flight");
}

function main() {
  let bin;
  try {
    bin = binaryPath();
    fs.accessSync(bin, fs.constants.X_OK);
  } catch (err) {
    const why = err.code ? `the binary is missing or not executable at ${bin}` : err.message;
    console.error(`satmux-flight: ${why}`);
    console.error("Reinstall the package, or use: curl -fsSL https://raw.githubusercontent.com/alexg0/satmux-flight/master/install.sh | sh");
    process.exit(1);
  }

  // The child gets the terminal directly; signals are forwarded so Ctrl-C reaches the client, not just this wrapper.
  const child = spawn(bin, process.argv.slice(2), { stdio: "inherit" });
  for (const sig of ["SIGINT", "SIGTERM", "SIGHUP"]) {
    process.on(sig, () => child.kill(sig));
  }
  child.on("error", (err) => {
    console.error(`satmux-flight: cannot start ${bin}: ${err.message}`);
    process.exit(1);
  });
  child.on("exit", (code, signal) => {
    if (signal) {
      process.removeAllListeners(signal);
      process.kill(process.pid, signal);
      return;
    }
    process.exit(code === null ? 1 : code);
  });
}

if (require.main === module) {
  main();
} else {
  module.exports = { binaryPath };
}

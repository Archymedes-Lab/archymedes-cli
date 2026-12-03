import { spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { chmod, mkdtemp, readFile, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { TARGETS, packageName } from "./build-go";

const root = fileURLToPath(new URL("../../", import.meta.url));
const artifacts = path.resolve(process.argv[2] ?? path.join(root, "artifacts"));
const registry = "https://registry.npmjs.org/";
const { name, version, optionalDependencies } = JSON.parse(await readFile(path.join(root, "packages/friday-cli/package.json"), "utf8"));
const archive = path.join(artifacts, `archymedes-friday-${version}.tgz`);

function run(args: string[], cwd = root): Promise<{ stdout: string; stderr: string; exit: number | null }> {
  return new Promise((resolve, reject) => {
    const child = spawn(args[0], args.slice(1), { cwd, stdio: ["ignore", "pipe", "pipe"] });
    let stdout = "";
    let stderr = "";
    child.stdout.setEncoding("utf8").on("data", (chunk) => { stdout += chunk; });
    child.stderr.setEncoding("utf8").on("data", (chunk) => { stderr += chunk; });
    child.once("error", reject);
    child.once("close", (exit) => resolve({ stdout, stderr, exit }));
  });
}

async function checked(args: string[], cwd?: string): Promise<string> {
  const { stdout, stderr, exit } = await run(args, cwd);
  if (exit !== 0) throw new Error(`${args[0]} ${args[1]} failed\n${stderr || stdout}`);
  return stdout;
}

async function npm(...args: string[]) {
  return run(["npm", ...args, "--registry", registry, "--fetch-retries=1"]);
}

async function digest(file: string, algorithm: string) {
  return createHash(algorithm).update(await readFile(file)).digest("hex");
}

async function published(packageName: string) {
  const spec = `${packageName}@${version}`;
  const result = await npm("view", spec, "version", "--json", "--prefer-online");
  if (result.exit === 0 && JSON.parse(result.stdout) === version) return true;
  if (result.exit !== 0 && result.stderr.includes("code E404")) return false;
  throw new Error(`Could not determine whether ${spec} is published\n${result.stderr || result.stdout}`);
}

const expectedSha = (await readFile(`${archive}.sha256`, "utf8")).trim().split(/\s+/)[0];
if (await digest(archive, "sha256") !== expectedSha) throw new Error(`Checksum mismatch for ${archive}`);
const packed = JSON.parse(await checked(["tar", "-xzOf", archive, "package/package.json"]));
const platforms = TARGETS.map((target) => ({
  name: packageName(target),
  directory: path.join(artifacts, "npm", `friday-${target.platform}-${target.arch}`),
  binary: target.platform === "win32" ? "friday.exe" : "friday",
}));
if (packed.name !== name || packed.version !== version) throw new Error(`Unexpected package in ${archive}`);
for (const platform of platforms) {
  if (optionalDependencies[platform.name] !== version || packed.optionalDependencies?.[platform.name] !== version) {
    throw new Error(`Expected ${platform.name}@${version} in the CLI's optional dependencies`);
  }
}

type Stage = { id: string; packageName: string; version: string; shasum: string; tag: string };
const currentStages = await npm("stage", "list", "--json");
if (currentStages.exit !== 0) throw new Error(`Could not list staged packages\n${currentStages.stderr}`);
const staged: Stage[] = JSON.parse(currentStages.stdout);
const temporary = await mkdtemp(path.join(os.tmpdir(), "friday-stage-"));
try {
  async function stage(item: { name: string } | (typeof platforms)[number]) {
    const spec = `${item.name}@${version}`;
    if (await published(item.name)) {
      console.log(`Published ${spec}`);
      return;
    }

    let tarball = archive;
    if ("directory" in item) {
      const manifest = JSON.parse(await readFile(path.join(item.directory, "package.json"), "utf8"));
      if (manifest.name !== item.name || manifest.version !== version) throw new Error(`Unexpected manifest in ${item.directory}`);
      // GitHub Actions' artifact download flattens Unix file modes.
      await chmod(path.join(item.directory, "bin", item.binary), 0o755);
      tarball = path.join(temporary, `${item.name.split("/")[1]}.tgz`);
      await checked([process.execPath, "pm", "pack", "--ignore-scripts", "--filename", tarball], item.directory);
    }

    const previous = staged.find((entry) => entry.packageName === item.name && entry.version === version);
    if (previous) {
      if (previous.shasum !== await digest(tarball, "sha1") || previous.tag !== "latest") {
        throw new Error(`Existing stage ${previous.id} for ${spec} differs from the expected tarball or tag`);
      }
      console.log(`Already staged ${spec} (${previous.id})`);
      return;
    }
    const result = await npm("stage", "publish", tarball, "--access", "public", "--tag", "latest", "--ignore-scripts", "--json");
    if (result.exit !== 0) throw new Error(`Could not stage ${spec}\n${result.stderr || result.stdout}`);
    console.log(`Staged ${spec}`);
  }

  const results = await Promise.allSettled(platforms.map(stage));
  const failures = results.flatMap((result) => result.status === "rejected" ? [result.reason] : []);
  if (failures.length) throw new AggregateError(failures, "Could not prepare all platform packages");
  await stage({ name });
} finally {
  await rm(temporary, { recursive: true, force: true });
}

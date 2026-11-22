import type { ArchymedesWorkspace } from "./backends";
import { HOOKS_DIRECTORY, HookRegistry, type HookSource } from "../hooks";
import { discoverMcpServers, McpConnection, McpToolProvider } from "../mcp";
import { discoverPlugins } from "./plugins";
import { defaultMcpServers } from "./shared-context";
import { SkillToolProvider, SKILLS_DIRECTORY } from "../skills";
import type { ToolProvider } from "./tool-providers";

/**
 * Assembles every skill, hook and MCP source — top-level and plugin-bundled — for one session, so
 * `ArchymedesAgent` has one call to make rather than reimplementing plugin unbundling itself.
 *
 * Everything is discovered and executed through `ArchymedesWorkspace`, so a `.archymedes` directory committed to
 * a repository behaves identically whether the session runs locally, in E2B, or in Docker. The one
 * thing that is not workspace-relative is an MCP server *process*: `.archymedes/mcp.json` says which
 * servers to start, but Archymedes spawns them on the machine Archymedes itself runs on, which is the same
 * machine either way.
 *
 * MCP connections are live processes — `dispose()` kills every one of them and must be called when
 * the session ends, the same lifecycle `E2BWorkspace.dispose()` already has for its own resource.
 */
export type LocalExternalTooling = {
  providers: ToolProvider[];
  hooks: HookRegistry;
  /** One entry per configured MCP server: its transport and the tools it offered, or its failure. */
  mcpServers(): Promise<McpServerStatus[]>;
  dispose(): Promise<void>;
};

/**
 * The one provider that is always present rather than configured: the top-level `.archymedes/skills`
 * reader, which exists whether or not the directory does.
 *
 * Named here so a caller can tell it apart from a source the user actually declared. Reporting
 * "loaded but offering no tools" is useful for an MCP server or plugin someone put in a manifest —
 * that usually means a wrong path — but for this one it is just the ordinary state of a project
 * with no skills, and saying it to every such user is noise dressed as a warning.
 */
export const IMPLICIT_SKILL_PROVIDER_ID = "local-skills";

export type McpServerStatus = {
  id: string;
  transport: "stdio" | "http";
  tools: string[];
  /** Present when the server could not be reached or listed — the reason, for display. */
  error?: string;
};

export async function loadLocalExternalTooling(
  workspace: ArchymedesWorkspace,
  environment: Record<string, string | undefined> = process.env,
): Promise<LocalExternalTooling> {
  const providers: ToolProvider[] = [new SkillToolProvider(IMPLICIT_SKILL_PROVIDER_ID, SKILLS_DIRECTORY, workspace)];
  const hookSources: HookSource[] = [HOOKS_DIRECTORY];
  const connections: McpConnection[] = [];

  // Built-in servers first (today: the shared context layer, `ctx`, when a key is configured). A
  // project that declares a server with the same id in `.archymedes/mcp.json` replaces the default —
  // the repository's own declaration is the more specific one.
  const declared = await discoverMcpServers(workspace);
  const declaredIds = new Set(declared.map((server) => server.id));
  const defaults = (await defaultMcpServers(environment).catch(() => [])).filter((server) => !declaredIds.has(server.id));
  for (const serverConfig of [...defaults, ...declared]) {
    const connection = new McpConnection(serverConfig);
    connections.push(connection);
    providers.push(new McpToolProvider(connection, serverConfig.id));
  }

  for (const { manifest, directory } of await discoverPlugins(workspace)) {
    providers.push(new SkillToolProvider(`plugin:${manifest.name}`, `${directory}/skills`, workspace));
    hookSources.push(`${directory}/hooks`);
    for (const serverConfig of manifest.mcpServers) {
      const connection = new McpConnection(serverConfig);
      connections.push(connection);
      providers.push(new McpToolProvider(connection, `plugin:${manifest.name}:${serverConfig.id}`));
    }
  }

  return {
    providers,
    hooks: new HookRegistry(hookSources, workspace),
    // Listed per server with its own error rather than one failure hiding the rest: a project with
    // five servers where one has a wrong path should still see the other four working.
    mcpServers: async () => {
      const statuses = await Promise.all(connections.map(async (connection) => {
        const base = { id: connection.config.id, transport: ("command" in connection.config ? "stdio" : "http") as "stdio" | "http", tools: [] as string[] };
        try {
          return { ...base, tools: (await connection.listTools()).map((tool) => tool.name) };
        } catch (error) {
          return { ...base, error: error instanceof Error ? error.message : String(error) };
        }
      }));
      return statuses;
    },
    dispose: async () => {
      for (const connection of connections) connection.close();
    },
  };
}

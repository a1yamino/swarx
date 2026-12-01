import fs from "node:fs";

export default function (pi) {
  const configPath = process.env.SWARX_PI_BRIDGE_CONFIG || "";
  if (!configPath) {
    throw new Error("SWARX_PI_BRIDGE_CONFIG is required");
  }
  const cfg = JSON.parse(fs.readFileSync(configPath, "utf8"));
  const nonce = String(cfg.nonce || "");
  if (!nonce) {
    throw new Error("swarx pi bridge nonce is required");
  }

  const servers = Array.isArray(cfg.mcpServers) ? cfg.mcpServers : [];
  for (const srv of servers) {
    if (!srv || !srv.name || !srv.command) {
      continue;
    }
    const mcpCfg = {
      command: srv.command,
      args: Array.isArray(srv.args) ? srv.args : [],
      exposure: "direct",
    };
    if (srv.env && typeof srv.env === "object") {
      mcpCfg.env = srv.env;
    }
    if (srv.description) {
      mcpCfg.description = srv.description;
    }
    pi.registerMcpServer(srv.name, mcpCfg);
  }

  // Always install the permission gate unconditionally in worker mode so no
  // tool can execute without explicit Go-side approval (fail closed).
  pi.on("tool_call", async (event, ctx) => {
    try {
      const payload = JSON.stringify({
        nonce,
        toolCallId: event?.toolCallId || "",
        parentToolCallId: event?.parentToolCallId || "",
        toolName: event?.toolName || "",
        input: event?.input && typeof event.input === "object" ? event.input : {},
        cwd: ctx?.cwd || "",
      });
      const ok = await ctx.ui.confirm("swarx_pi_perm", payload, {
        signal: ctx?.signal,
      });
      if (ok === true) {
        return;
      }
      return {
        block: true,
        reason: "Blocked by Swarx permission policy",
      };
    } catch (err) {
      return {
        block: true,
        reason: `Blocked by Swarx permission gate error: ${
          err instanceof Error ? err.message : String(err)
        }`,
      };
    }
  });

  pi.on("session_start", async (_event, ctx) => {
    ctx.ui.notify(
      JSON.stringify({
        kind: "swarx_pi_bridge_ready",
        nonce,
      }),
      "info"
    );
  });
}

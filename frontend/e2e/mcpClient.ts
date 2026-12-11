import { spawn, type ChildProcessWithoutNullStreams } from "node:child_process";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));

/** A scripted MCP client: it runs `<app> mcp` as Claude Code would, over stdio. */
export class MCPClient {
  private child: ChildProcessWithoutNullStreams;
  private buffer = "";
  private nextId = 1;
  private waiting = new Map<number, (message: any) => void>();
  readonly notifications: any[] = [];
  stderr = "";
  exited: Promise<number | null>;

  constructor(env: Record<string, string> = {}) {
    const state = JSON.parse(readFileSync(join(here, ".state.json"), "utf8"));
    this.child = spawn(state.server, ["mcp"], {
      env: { ...process.env, HOME: state.home, USERPROFILE: state.home, STM_MCP_SOCKET: state.mcpSocket, ...env },
    });
    this.child.stdout.setEncoding("utf8");
    this.child.stdout.on("data", (chunk: string) => this.read(chunk));
    this.child.stderr.on("data", (chunk) => (this.stderr += String(chunk)));
    this.exited = new Promise((done) => this.child.on("exit", (code) => done(code)));
  }

  private read(chunk: string) {
    this.buffer += chunk;
    let newline;
    while ((newline = this.buffer.indexOf("\n")) >= 0) {
      const line = this.buffer.slice(0, newline).trim();
      this.buffer = this.buffer.slice(newline + 1);
      if (!line) continue;
      const message = JSON.parse(line);
      const done = message.id !== undefined ? this.waiting.get(message.id) : undefined;
      if (done) {
        this.waiting.delete(message.id);
        done(message);
      } else {
        this.notifications.push(message);
      }
    }
  }

  request(method: string, params: any = {}, timeout = 30_000): Promise<any> {
    const id = this.nextId++;
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error(`${method} timed out; stderr: ${this.stderr}`)), timeout);
      this.waiting.set(id, (message) => {
        clearTimeout(timer);
        if (message.error) reject(new Error(`${method}: ${message.error.message}`));
        else resolve(message.result);
      });
      this.child.stdin.write(JSON.stringify({ jsonrpc: "2.0", id, method, params }) + "\n");
    });
  }

  notify(method: string, params: any = {}) {
    this.child.stdin.write(JSON.stringify({ jsonrpc: "2.0", method, params }) + "\n");
  }

  async initialize() {
    const result = await this.request("initialize", {
      protocolVersion: "2025-06-18",
      capabilities: {},
      clientInfo: { name: "e2e-agent", version: "1.0" },
    });
    this.notify("notifications/initialized");
    return result;
  }

  async toolNames(): Promise<string[]> {
    const result = await this.request("tools/list");
    return result.tools.map((tool: any) => tool.name);
  }

  /** Calls a tool and returns its text, and whether it is an error. */
  async call(name: string, args: any = {}, timeout = 30_000): Promise<{ text: string; isError: boolean; data: any }> {
    const result = await this.request("tools/call", { name, arguments: args }, timeout);
    const text = (result.content ?? []).map((c: any) => c.text).join("");
    let data: any = null;
    try {
      data = JSON.parse(text);
    } catch {
      // Plain text.
    }
    return { text, isError: !!result.isError, data };
  }

  /** Ends the session as a client does: it closes stdin. */
  async close() {
    this.child.stdin.end();
    const code = await Promise.race([this.exited, new Promise((done) => setTimeout(() => done("timeout"), 5_000))]);
    if (code === "timeout") this.child.kill();
  }
}

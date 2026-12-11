<script lang="ts">
  import { onDestroy, onMount } from "svelte";
  import {
    ClearMCPLog,
    CopyToClipboard,
    GetMCPLog,
    GetMCPLogClients,
    GetMCPSettings,
    SetMCPAskFirst,
    SetMCPLevel,
    SetMCPToolsEnabled,
  } from "../../bindings/ssh-tunnel-manager/app";
  import { EventsOn, errorText } from "../lib/runtime";
  import { showToast } from "../stores/toast";
  import { tunnels, remoteDesktops } from "../stores/tunnels";
  import Select from "../components/Select.svelte";
  import { MCP_LEVELS, groupTools, logResultClass, formatLogTime } from "../lib/mcp.js";

  let settings: any = null;
  let log: any[] = [];
  let logClients: string[] = [];
  let logTunnel = "";
  let logClient = "";
  let error = "";
  const offs: Array<() => void> = [];

  $: groups = (settings ? groupTools(settings.groups, settings.tools) : []) as any[];
  $: tunnelOptions = [
    { value: "", label: "All tunnels" },
    ...$tunnels.map((t) => ({ value: t.id, label: t.name })),
    ...$remoteDesktops.map((d) => ({ value: d.id, label: d.name })),
  ];
  $: clientOptions = [{ value: "", label: "All clients" }, ...logClients.map((c) => ({ value: c, label: c }))];

  async function load() {
    try {
      settings = await GetMCPSettings();
      error = "";
    } catch (e) {
      error = errorText(e);
    }
  }

  async function loadLog() {
    try {
      [log, logClients] = await Promise.all([GetMCPLog(logTunnel, logClient), GetMCPLogClients()]);
      log = [...(log ?? [])].reverse();
    } catch (e) {
      error = errorText(e);
    }
  }

  async function run(action: () => Promise<unknown>) {
    try {
      await action();
    } catch (e) {
      showToast(errorText(e), "error");
    }
    await load();
  }

  async function copy(text: string, what: string) {
    await run(async () => {
      await CopyToClipboard(text);
      showToast(`Copied the ${what}`, "success");
    });
  }

  async function clearLog() {
    await run(ClearMCPLog);
    await loadLog();
  }

  onMount(() => {
    void load();
    void loadLog();
    offs.push(EventsOn("mcp:changed", () => void (load(), loadLog())));
    offs.push(EventsOn("mcp:log", () => void loadLog()));
  });
  onDestroy(() => offs.forEach((off) => off()));
</script>

<h2>MCP</h2>
<p class="lead">
  Lets AI agents such as Claude Code work with your tunnels through the Model Context Protocol. The agent talks to this app; the
  connections stay here. Passwords, passphrases and private keys are never given out, and an agent cannot accept a host key.
</p>
{#if error}<p class="error">{error}</p>{/if}
{#if settings}
  <div class="field">
    <span>Access</span>
    <span class="segmented" data-testid="mcp-level">
      {#each MCP_LEVELS as level}
        <button
          type="button"
          class:on={settings.level === level.value}
          data-testid={`mcp-level-${level.value}`}
          title={level.hint}
          on:click={() => run(() => SetMCPLevel(level.value))}>{level.label}</button
        >
      {/each}
    </span>
  </div>
  <p class="note" data-testid="mcp-level-hint">{MCP_LEVELS.find((l) => l.value === settings.level)?.hint}</p>
  {#if settings.level !== "off" && !settings.listening}
    <p class="error" data-testid="mcp-not-listening">The app could not open its MCP socket. The app log says why.</p>
  {/if}

  <section class="section" data-testid="mcp-config">
    <h3>Connect an agent</h3>
    <p class="note">Register this app with an MCP client. Claude Code:</p>
    <code class="snippet" data-testid="mcp-claude-command">{settings.claudeCommand}</code>
    <div class="actions start">
      <button type="button" class="btn" data-testid="mcp-copy-command" on:click={() => copy(settings.claudeCommand, "command")}>Copy command</button>
      <button type="button" class="btn" data-testid="mcp-copy-json" on:click={() => copy(settings.jsonConfig, "JSON config")}>Copy JSON config</button>
    </div>
    <p class="note">The client starts this app in the background when it is not running. Each tunnel can override the access level in its settings.</p>
  </section>

  <section class="section" data-testid="mcp-clients">
    <h3>Connected agents</h3>
    {#each settings.clients as client}
      <div class="client" data-testid="mcp-client">
        <b>{client.name || "Unknown client"}</b>
        {#if client.version}<span class="muted">{client.version}</span>{/if}
        <span class="muted">since {formatLogTime(client.connected)}</span>
      </div>
    {:else}
      <p class="note" data-testid="mcp-no-clients">No agent is connected.</p>
    {/each}
  </section>

  <h3>Tools</h3>
  <p class="note">Turn off what agents should not use. Tools that ask first open a window where you allow or deny each action.</p>
  {#each groups as group}
    <section class="section group" data-testid={`mcp-group-${group.id}`}>
      <h3>{group.label}</h3>
      {#each [{ kind: "Read", tools: group.read }, { kind: "Write", tools: group.write }] as part}
        {#if part.tools.length}
          <div class="kind">{part.kind}</div>
          {#each part.tools as tool}
            <div class="tool" data-testid={`mcp-tool-${tool.name}`}>
              <label class="check" title={tool.description}>
                <input
                  type="checkbox"
                  checked={tool.enabled}
                  data-testid={`mcp-tool-enabled-${tool.name}`}
                  on:change={(e) => run(() => SetMCPToolsEnabled([tool.name], e.currentTarget.checked))}
                />
                <span>{tool.title} <code>{tool.name}</code></span>
              </label>
              {#if tool.consent}
                <label class="check ask" title={`Asks ${tool.consent === "always" ? "every time" : tool.consentNote}`}>
                  <input
                    type="checkbox"
                    checked={tool.askFirst}
                    disabled={!tool.enabled}
                    data-testid={`mcp-ask-${tool.name}`}
                    on:change={(e) => run(() => SetMCPAskFirst(tool.name, e.currentTarget.checked))}
                  />
                  Ask first{#if tool.consent === "sometimes"}<span class="muted">&nbsp;{tool.consentNote}</span>{/if}
                </label>
              {/if}
            </div>
          {/each}
        {/if}
      {/each}
    </section>
  {/each}

  <section class="section" data-testid="mcp-log">
    <h3>Activity</h3>
    <div class="log-tools">
      <Select testid="mcp-log-tunnel" ariaLabel="Tunnel" value={logTunnel} options={tunnelOptions} on:change={(e) => ((logTunnel = e.detail), loadLog())} />
      <Select testid="mcp-log-client" ariaLabel="Client" value={logClient} options={clientOptions} on:change={(e) => ((logClient = e.detail), loadLog())} />
      <button type="button" class="btn" data-testid="mcp-log-refresh" on:click={loadLog}>Refresh</button>
      <button type="button" class="btn" data-testid="mcp-log-clear" disabled={!log.length} on:click={clearLog}>Clear</button>
    </div>
    <div class="log" data-testid="mcp-log-entries">
      {#each log as entry}
        <div class="log-line" data-testid="mcp-log-line" data-result={entry.result}>
          <time title={entry.time}>{formatLogTime(entry.time)}</time>
          <b class={logResultClass(entry.result)}>{entry.result}</b>
          <span
            >{entry.client}{#if entry.tool}: {entry.tool}{/if}{#if entry.tunnel}&nbsp;<em>{entry.tunnel}</em>{/if}{#if entry.args}<small> {entry.args}</small>{/if}{#if entry.detail}<small> · {entry.detail}</small>{/if}</span
          >
        </div>
      {:else}
        <p class="note" data-testid="mcp-log-empty">Nothing yet. The newest 1000 calls show here; the full log is mcp.log next to the app log.</p>
      {/each}
    </div>
  </section>
{/if}

<style>
  h2 {
    margin: 0 0 3px;
    font-size: 14px;
  }
  h3 {
    margin: 16px 0 6px;
    font-size: 12.5px;
    font-weight: 600;
  }
  .lead {
    margin: 0 0 12px;
    color: var(--muted);
    line-height: 1.4;
  }
  .note {
    margin: 8px 0;
    color: var(--muted);
  }
  .muted {
    color: var(--muted);
  }
  .error {
    color: var(--error);
    margin: 6px 0;
  }
  .field {
    display: grid;
    grid-template-columns: 140px 1fr;
    align-items: center;
    gap: 10px;
    min-height: 34px;
    border-top: 1px solid var(--border-soft);
  }
  .field .segmented {
    justify-self: start;
  }
  .section {
    margin-top: 12px;
    padding: 4px 12px 12px;
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: var(--radius-lg);
  }
  .section h3 {
    margin: 6px 0 8px;
    color: var(--accent);
    font-size: 13px;
  }
  .snippet {
    display: block;
    padding: 6px 8px;
    background: var(--bg);
    border: 1px solid var(--border);
    border-radius: var(--radius);
    font: 11.5px/1.5 var(--mono);
    overflow-wrap: anywhere;
    user-select: text;
  }
  .actions {
    display: flex;
    gap: 6px;
    margin-top: 10px;
  }
  .client {
    display: flex;
    gap: 8px;
    align-items: baseline;
    min-height: 22px;
  }
  .kind {
    margin: 8px 0 2px;
    color: var(--muted);
    font-size: 11px;
    text-transform: uppercase;
    letter-spacing: 0.04em;
  }
  .tool {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 4px 12px;
    border-top: 1px solid var(--border-soft);
  }
  .tool code {
    color: var(--muted);
    font-size: 11px;
  }
  .check {
    display: flex;
    align-items: center;
    gap: 7px;
    min-height: 26px;
  }
  .ask {
    color: var(--muted);
    font-size: 12px;
  }
  .log-tools {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 6px;
    margin-bottom: 8px;
  }
  .log-tools :global(.select) {
    min-width: 140px;
  }
  .log {
    max-height: 260px;
    overflow-y: auto;
    padding: 6px 8px;
    background: var(--bg);
    border: 1px solid var(--border);
    border-radius: var(--radius);
    font: 11.5px/1.5 var(--mono);
  }
  .log-line {
    display: flex;
    gap: 8px;
    align-items: baseline;
  }
  .log-line time {
    flex: none;
    color: var(--muted);
  }
  .log-line b {
    flex: none;
    font-weight: 500;
    color: var(--muted);
  }
  .log-line b.ok {
    color: var(--live);
  }
  .log-line b.warn {
    color: var(--warning);
  }
  .log-line b.error {
    color: var(--error);
  }
  .log-line span {
    min-width: 0;
    overflow-wrap: anywhere;
  }
  .log-line em {
    font-style: normal;
    color: var(--accent);
  }
  .log-line small {
    color: var(--muted);
    font-size: 11px;
  }
</style>

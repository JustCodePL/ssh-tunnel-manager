<script lang="ts">
  import { createEventDispatcher, onDestroy, onMount, tick } from "svelte";
  import { StartCommand, StopCommand, BindTabSession, PingEvents } from "../../bindings/ssh-tunnel-manager/app";
  import { createEventScope, errorText, waitForEvents } from "../lib/runtime";
  import { appendOutput, describeResult, COMMAND_TIMEOUTS, type OutputSegment } from "../lib/command.js";
  import type { TunnelConfig } from "../types";
  import Select from "./Select.svelte";

  export let tunnel: TunnelConfig;
  export let tabId = "";

  const dispatch = createEventDispatcher<{ close: void }>();
  const events = createEventScope();

  let command = "";
  let timeout = "60";
  let runId = "";
  let starting = false;
  let running = false;
  let finished = false;
  let error = "";
  let summary = "";
  let hint = "";
  let segments: OutputSegment[] = [];
  let trimmed = false;
  let outputEl: HTMLElement;
  let inputEl: HTMLInputElement;
  // Events that arrived while StartCommand had not yet returned the run's ID.
  let early: { kind: "output" | "done"; data: any }[] = [];
  let destroyed = false;
  // The finished command's own record: the beginning and end of each stream.
  let result: any = null;
  let showKept = false;

  function onOutput(data: { runId: string; stream: string; data: string }) {
    if (starting && !runId) {
      early.push({ kind: "output", data });
      return;
    }
    if (data.runId !== runId) return;
    const next = appendOutput(segments, data.stream, data.data);
    segments = next.segments;
    trimmed = trimmed || next.trimmed;
    void scrollToEnd();
  }

  function onDone(data: { runId: string; result: any; error?: string }) {
    if (starting && !runId) {
      early.push({ kind: "done", data });
      return;
    }
    if (data.runId !== runId) return;
    running = false;
    finished = true;
    if (data.error) error = data.error;
    result = data.result;
    const described = describeResult(data.result);
    summary = described.summary;
    hint = described.hint;
  }

  async function scrollToEnd() {
    await tick();
    if (outputEl) outputEl.scrollTop = outputEl.scrollHeight;
  }

  async function run() {
    if (running || starting || !command.trim()) return;
    segments = [];
    trimmed = false;
    error = "";
    summary = "";
    hint = "";
    finished = false;
    result = null;
    showKept = false;
    runId = "";
    early = [];
    starting = true;
    try {
      const id = await StartCommand(tunnel.id, command, Number(timeout));
      if (destroyed) {
        // The tab closed while the command was starting.
        void StopCommand(id);
        return;
      }
      runId = id;
      running = true;
      if (tabId) void BindTabSession(tabId, "command", id);
    } catch (e) {
      error = errorText(e);
    } finally {
      starting = false;
    }
    for (const item of early.splice(0)) {
      if (item.kind === "output") onOutput(item.data);
      else onDone(item.data);
    }
  }

  async function stop() {
    if (runId) await StopCommand(runId);
  }

  function onKey(event: KeyboardEvent) {
    if (event.key === "Enter") {
      event.preventDefault();
      void run();
    }
  }

  onMount(async () => {
    events.on("command:output", onOutput);
    events.on("command:done", onDone);
    await waitForEvents(PingEvents);
    inputEl?.focus();
  });
  onDestroy(() => {
    destroyed = true;
    events.off();
    if (running && runId) void StopCommand(runId);
  });
</script>

<div class="tool-root" data-testid="command-window">
  <div class="tool-bar command-bar">
    <span class="prompt">$</span>
    <input
      class="command-input"
      data-testid="command-input"
      bind:this={inputEl}
      bind:value={command}
      on:keydown={onKey}
      placeholder="ping -c 4 127.0.0.1"
      spellcheck="false"
      autocomplete="off"
      disabled={running}
    />
    <Select bind:value={timeout} options={COMMAND_TIMEOUTS} ariaLabel="Time limit" testid="command-timeout" />
    {#if running}
      <button type="button" class="btn" data-testid="command-stop" on:click={stop}>Stop</button>
    {:else}
      <button type="button" class="btn primary" data-testid="command-run" disabled={starting || !command.trim()} on:click={run}>Run</button>
    {/if}
  </div>
  <div class="tool-body output" bind:this={outputEl} data-testid="command-output">
    {#if !segments.length && !running && !finished && !error}
      <p class="tool-message">Runs on {tunnel.name} without a terminal: a command that asks for input, such as a sudo password, gets none. Use the Terminal for those.</p>
    {/if}
    {#if showKept && result}
      <pre data-testid="command-kept">{result.stdout}{#if result.stderr}<span class="stderr">{result.stderr}</span>{/if}</pre>
    {:else}
      {#if trimmed}<div class="trimmed">Earlier output was trimmed.</div>{/if}
      <pre>{#each segments as segment}<span class:stderr={segment.stream === "stderr"}>{segment.text}</span>{/each}</pre>
    {/if}
  </div>
  {#if running || finished || error}
    <div class="status" data-testid="command-status" data-state={running ? "running" : "finished"}>
      {#if running}
        <span>Running…</span>
      {:else}
        <span class:error={!!error}>{error || summary}</span>
        {#if hint}<span class="hint" data-testid="command-hint">{hint}</span>{/if}
        <span class="grow"></span>
        {#if result && (trimmed || result.stdoutOmitted || result.stderrOmitted)}
          <button type="button" class="btn" on:click={() => (showKept = !showKept)}>{showKept ? "Show live output" : "Show beginning and end"}</button>
        {/if}
        <button type="button" class="btn" data-testid="command-close" on:click={() => dispatch("close")}>Close</button>
      {/if}
    </div>
  {/if}
</div>

<style>
  .command-bar {
    gap: 6px;
  }
  .prompt {
    color: var(--muted);
    font-family: var(--mono);
  }
  .command-input {
    flex: 1;
    min-width: 0;
    font-family: var(--mono);
    font-size: 12px;
    padding: 4px 8px;
  }
  .output {
    font-family: var(--mono);
    font-size: 12px;
  }
  pre {
    margin: 0;
    padding: 8px 10px;
    white-space: pre-wrap;
    word-break: break-word;
  }
  .stderr {
    color: var(--error);
  }
  .trimmed {
    padding: 4px 10px;
    color: var(--muted);
    font-style: italic;
  }
  .status {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
    padding: 6px 10px;
    border-top: 1px solid var(--border-soft);
    font-size: 12px;
  }
  .status .error {
    color: var(--error);
  }
  .hint {
    color: var(--warning);
  }
  .grow {
    flex: 1;
  }
</style>

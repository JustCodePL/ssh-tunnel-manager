<script lang="ts">
  import { onDestroy, onMount } from "svelte";
  import { AnswerConsent, GetConsentRequest } from "../bindings/ssh-tunnel-manager/app";
  import { EventsOn, WindowClose, errorText } from "./lib/runtime";
  import { initSettings } from "./stores/settings";
  import { consentDetail, timeLeft } from "./lib/mcp.js";

  /** The request's ID, or "next" for the oldest waiting one. */
  export let requestId: string;

  let request: any = null;
  let error = "";
  let answered = false;
  let busy = false;
  let now = Date.now();
  const offs: Array<() => void> = [];
  $: shown = consentDetail(request?.detail ?? "");
  let clock: ReturnType<typeof setInterval>;

  async function load() {
    try {
      const next = await GetConsentRequest(requestId);
      // In "next" mode a new request replaces an answered one.
      if (!request || requestId !== "next" || next?.id !== request.id) {
        request = next;
        answered = false;
      }
      error = "";
    } catch (e) {
      request = null;
      error = errorText(e);
    }
  }

  async function answer(choice: "allow" | "session" | "deny") {
    if (!request || busy) return;
    busy = true;
    try {
      await AnswerConsent(request.id, choice);
      answered = true;
      if (requestId !== "next") void WindowClose().catch(() => window.close());
      else request = null;
    } catch (e) {
      error = errorText(e);
    } finally {
      busy = false;
    }
  }

  function onKey(event: KeyboardEvent) {
    if (event.key === "Escape") void answer("deny");
  }

  onMount(() => {
    void initSettings();
    void load();
    offs.push(EventsOn("consent:changed", () => void load()));
    clock = setInterval(() => (now = Date.now()), 1000);
  });
  onDestroy(() => {
    offs.forEach((off) => off());
    clearInterval(clock);
  });
</script>

<svelte:window on:keydown={onKey} />

<main class="consent" data-testid="consent">
  {#if request}
    <header>
      <h1 data-testid="consent-action">{request.action}</h1>
      <p class="who">
        <b data-testid="consent-client">{request.client || "An agent"}</b> wants to use <code>{request.tool}</code> on {request.target}.
      </p>
    </header>
    <pre class="detail" data-testid="consent-detail">{shown.text}</pre>
    {#if shown.hidden || shown.lines > 1}
      <p class="note" class:warn={shown.hidden} data-testid="consent-note">
        {#if shown.hidden}It contains characters that can hide text; they are shown as symbols.{/if}
        {#if shown.lines > 1}{shown.lines} lines: scroll to read all of it.{/if}
      </p>
    {/if}
    <p class="timer" data-testid="consent-timer">Denied automatically in {timeLeft(request.expiresAt, now)}.</p>
    <footer>
      <button type="button" class="btn danger" data-testid="consent-deny" disabled={busy} on:click={() => answer("deny")}>Deny</button>
      <span class="spacer"></span>
      <button type="button" class="btn" data-testid="consent-session" disabled={busy} on:click={() => answer("session")} title="Until the app quits, this agent may do this on the same target without asking"
        >Allow for this session</button
      >
      <button type="button" class="btn primary" data-testid="consent-allow" disabled={busy} on:click={() => answer("allow")}>Allow</button>
    </footer>
  {:else}
    <p class="empty" data-testid="consent-empty">{error || (answered ? "Answered." : "Nothing is waiting for your answer.")}</p>
  {/if}
</main>

<style>
  .consent {
    display: flex;
    flex-direction: column;
    gap: 10px;
    height: 100vh;
    padding: 18px 20px 16px;
    box-sizing: border-box;
    background: var(--bg);
    color: var(--text);
    font-size: 13px;
  }
  h1 {
    margin: 0 0 4px;
    font-size: 15px;
  }
  .who {
    margin: 0;
    color: var(--muted);
    line-height: 1.4;
  }
  .who b {
    color: var(--text);
  }
  .detail {
    flex: 1;
    min-height: 60px;
    margin: 0;
    padding: 8px 10px;
    overflow: auto;
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: var(--radius);
    font: 12px/1.5 var(--mono);
    white-space: pre-wrap;
    overflow-wrap: anywhere;
    user-select: text;
  }
  .note {
    margin: 0;
    color: var(--muted);
    font-size: 12px;
  }
  .note.warn {
    color: var(--error);
    font-weight: 600;
  }
  .timer {
    margin: 0;
    color: var(--muted);
    font-size: 12px;
  }
  footer {
    display: flex;
    gap: 6px;
  }
  .spacer {
    flex: 1;
  }
  .empty {
    margin: auto;
    color: var(--muted);
  }
</style>

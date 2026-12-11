/** The app-wide MCP access levels, in the order the settings show them. */
export const MCP_LEVELS = [
  { value: "off", label: "Off", hint: "Agents see only a status tool that says MCP is off." },
  { value: "read", label: "Read only", hint: "Agents can read tunnels, files, server load and logs, and download files to this computer. They change nothing on servers or in your tunnels." },
  { value: "write", label: "Read & write", hint: "Agents can also change things; destructive actions ask you first." },
  { value: "bypass", label: "Bypass", hint: "Read & write without asking: no consent windows. Use with care." },
];

/** The per-tunnel choices: inherit the app's level or override it. */
export const MCP_OVERRIDES = [
  { value: "", label: "Same as the app" },
  ...MCP_LEVELS.map(({ value, label }) => ({ value, label })),
];

/**
 * Sorts tools into their groups, read tools apart from write tools.
 * @param {{id: string, label: string}[]} groups
 * @param {{group: string, write: boolean}[]} tools
 */
export function groupTools(groups, tools) {
  return groups.map((group) => {
    const members = tools.filter((tool) => tool.group === group.id);
    return {
      ...group,
      read: members.filter((tool) => !tool.write),
      write: members.filter((tool) => tool.write),
    };
  });
}

/**
 * The colour class of a log entry's result.
 * @param {string} result
 */
export function logResultClass(result) {
  if (result === "ok" || result === "connected" || result.startsWith("allowed")) return "ok";
  if (result === "denied") return "warn";
  if (result === "error") return "error";
  return "";
}

/**
 * A log time as hours, minutes and seconds, with the date when it is not today.
 * @param {string} time ISO time
 * @param {Date} [now]
 */
export function formatLogTime(time, now = new Date()) {
  const date = new Date(time);
  if (Number.isNaN(date.getTime())) return "";
  const pad = (/** @type {number} */ n) => String(n).padStart(2, "0");
  const clock = `${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;
  if (date.toDateString() === now.toDateString()) return clock;
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${clock}`;
}

/**
 * How long until a consent request expires, as "1:59".
 * @param {string} expiresAt ISO time
 * @param {number} [now] milliseconds
 */
export function timeLeft(expiresAt, now = Date.now()) {
  const ms = Math.max(0, new Date(expiresAt).getTime() - now);
  const seconds = Math.ceil(ms / 1000);
  return `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, "0")}`;
}

/**
 * What a consent request will do, with characters that hide text made
 * visible: control characters other than line breaks and tabs show as their
 * Unicode symbol (␛, ␍), direction overrides as ⟦U+202E⟧.
 * @param {string} detail
 * @returns {{ text: string, lines: number, hidden: boolean }}
 */
export function consentDetail(detail) {
  let hidden = false;
  const text = (detail || "").replace(
    // eslint-disable-next-line no-control-regex
    /[\u0000-\u0008\u000b-\u001f\u007f​-‏‪-‮⁦-⁩﻿]/g,
    (ch) => {
      hidden = true;
      const code = ch.charCodeAt(0);
      if (code < 0x20) return String.fromCharCode(0x2400 + code);
      if (code === 0x7f) return "␡";
      return `⟦U+${code.toString(16).toUpperCase().padStart(4, "0")}⟧`;
    },
  );
  const lines = text === "" ? 0 : text.split("\n").length;
  return { text, lines, hidden };
}

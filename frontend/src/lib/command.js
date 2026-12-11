/** How long a command may run, the same choices the MCP command tool has. */
export const COMMAND_TIMEOUTS = [
  { value: "60", label: "60 s" },
  { value: "120", label: "2 min" },
  { value: "300", label: "5 min" },
  { value: "600", label: "10 min" },
];

/** The Command window keeps at most this many characters of output. */
export const OUTPUT_LIMIT = 256 * 1024;

/**
 * @typedef {{stream: string, text: string}} OutputSegment
 */

/**
 * Adds output to what the window shows, joining text of the same stream and
 * dropping the oldest text past OUTPUT_LIMIT.
 * @param {OutputSegment[]} segments
 * @param {string} stream "stdout" or "stderr"
 * @param {string} text
 * @param {number} [limit]
 * @returns {{segments: OutputSegment[], trimmed: boolean}}
 */
export function appendOutput(segments, stream, text, limit = OUTPUT_LIMIT) {
  const next = segments.slice();
  const last = next[next.length - 1];
  if (last && last.stream === stream) next[next.length - 1] = { stream, text: last.text + text };
  else next.push({ stream, text });
  let total = next.reduce((sum, s) => sum + s.text.length, 0);
  let trimmed = false;
  while (total > limit && next.length) {
    const over = total - limit;
    if (next[0].text.length <= over) {
      total -= next[0].text.length;
      next.shift();
    } else {
      next[0] = { stream: next[0].stream, text: next[0].text.slice(over) };
      total -= over;
    }
    trimmed = true;
  }
  return { segments: next, trimmed };
}

/**
 * @param {{exitCode?: number | null, signal?: string, timedOut?: boolean, stopped?: boolean, durationMs?: number,
 *   stdoutOmitted?: number, stderrOmitted?: number, hint?: string} | undefined} result
 * @returns {{summary: string, hint: string}} one line about how the command ended
 */
export function describeResult(result) {
  if (!result) return { summary: "", hint: "" };
  const seconds = ((result.durationMs ?? 0) / 1000).toFixed(1);
  let how;
  if (result.stopped) how = "Stopped";
  else if (result.timedOut) how = "Timed out";
  else if (result.signal) how = `Killed by SIG${result.signal}`;
  else if (result.exitCode === null || result.exitCode === undefined) how = "Ended without an exit code";
  else how = `Exit code ${result.exitCode}`;
  let summary = `${how} after ${seconds} s`;
  const omitted = (result.stdoutOmitted ?? 0) + (result.stderrOmitted ?? 0);
  if (omitted > 0) summary += `, ${omitted} bytes of output omitted in the middle`;
  return { summary, hint: result.hint ?? "" };
}

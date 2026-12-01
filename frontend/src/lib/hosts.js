/**
 * Reports whether an address names this computer: localhost, 127.0.0.1 or
 * ::1. Mirrors isLoopbackHost in internal/ssh/forward_dial.go.
 * @param {string | undefined} host
 * @returns {boolean}
 */
export function isLoopbackHost(host) {
  let h = (host ?? "").trim().toLowerCase();
  if (h.startsWith("[") && h.endsWith("]")) h = h.slice(1, -1);
  if (h.endsWith(".")) h = h.slice(0, -1);
  if (h === "localhost" || h === "127.0.0.1") return true;
  // ::1 in any spelling: every group zero but a final 1.
  if (!/^[0-9a-f:]+$/.test(h) || !h.includes(":") || h.split("::").length > 2) return false;
  const [head, tail] = h.includes("::") ? h.split("::") : [h, undefined];
  const groups = [...(head ? head.split(":") : []), ...(tail ? tail.split(":") : [])];
  if (tail === undefined ? groups.length !== 8 : groups.length > 7) return false;
  if (groups.length === 0 || groups.some((g) => g.length === 0 || g.length > 4)) return false;
  return Number.parseInt(groups[groups.length - 1], 16) === 1 && groups.slice(0, -1).every((g) => Number.parseInt(g, 16) === 0);
}

/**
 * Reports whether a host's SSH server is this computer's own: a loopback
 * address on the standard port, reached without a jump host or proxy command.
 * The app always resolves forward host names itself for such a server. Mirrors
 * resolvesForwardsLocally in internal/ssh/forward_dial.go.
 * @param {{ host?: string, port?: number | string, proxyJump?: string, proxyCommand?: string }} cfg
 * @returns {boolean}
 */
export function isLocalSSHServer(cfg) {
  if ((cfg.proxyJump ?? "").trim() || (cfg.proxyCommand ?? "").trim()) return false;
  const port = Number(cfg.port || 22);
  return port === 22 && isLoopbackHost(cfg.host);
}

import { get, writable, derived } from "svelte/store";
import type { TunnelConfig, TunnelStatus, StatusEvent, ConfigFileInfo, RemoteDesktop } from "../types";
import { AddRemoteDesktop, CheckRemoteDesktops, DeleteRemoteDesktop, DuplicateRemoteDesktop, GetRemoteDesktops, UpdateRemoteDesktop, ImportPreviewRemoteDesktops, ImportRemoteDesktops } from "../../bindings/ssh-tunnel-manager/app";
import { AddGroup, GetGroups, RemoveGroup, GetTunnels, GetTunnelStatuses, AddTunnel, UpdateTunnel, DeleteTunnel, ConnectTunnel, DisconnectTunnel, SelectFile, ImportPreview, ImportTunnels, SelectSaveFile, ExportTunnels, SetTunnelPinned, ConnectGroup, RenameGroup, GetIncludedConfigFiles, GetConnectionTools } from "../../bindings/ssh-tunnel-manager/app";
import { EventsOn } from "../lib/runtime";
import { showToast } from "./toast";
import { askConfirm } from "./confirm";
import { isLive } from "../lib/rowLayout.js";

export const tunnels = writable<TunnelConfig[]>([]);
export const statuses = writable<Record<string, StatusEvent>>({});
export const loading = writable(true);
/** Groups created by hand. Others exist because a tunnel names them. */
export const groups = writable<string[]>([]);
export const includedConfigFiles = writable<ConfigFileInfo[]>([]);
/** Remote desktops reached without SSH. */
export const remoteDesktops = writable<RemoteDesktop[]>([]);
/** Result of the last reachability check, by remote desktop ID. */
export const reachability = writable<Record<string, "checking" | "up" | "down">>({});

export async function loadTunnels() {
  loading.set(true);
  try {
    const [cfgs, sts, includes, saved, desktops] = await Promise.all([
      GetTunnels(),
      GetTunnelStatuses(),
      GetIncludedConfigFiles(),
      GetGroups(),
      GetRemoteDesktops(),
    ]);
    groups.set(saved ?? []);
    remoteDesktops.set((desktops || []) as unknown as RemoteDesktop[]);
    tunnels.set((cfgs || []) as unknown as TunnelConfig[]);
    statuses.set((sts || {}) as unknown as Record<string, StatusEvent>);
    includedConfigFiles.set((includes || []) as unknown as ConfigFileInfo[]);
  } finally {
    loading.set(false);
  }
}

export async function addTunnel(t: TunnelConfig): Promise<void> {
  await AddTunnel(t as any);
  await loadTunnels();
}

export async function updateTunnel(t: TunnelConfig): Promise<void> {
  await UpdateTunnel(t as any);
  await loadTunnels();
}

export async function deleteTunnel(id: string): Promise<void> {
  await DeleteTunnel(id);
  await loadTunnels();
}

export async function addRemoteDesktop(d: RemoteDesktop): Promise<void> {
  await AddRemoteDesktop(d as any);
  await loadTunnels();
}

export async function updateRemoteDesktop(oldName: string, d: RemoteDesktop): Promise<void> {
  await UpdateRemoteDesktop(oldName, d as any);
  await loadTunnels();
}

export async function deleteRemoteDesktop(name: string): Promise<void> {
  await DeleteRemoteDesktop(name);
  await loadTunnels();
}

export async function duplicateRemoteDesktop(name: string): Promise<RemoteDesktop> {
  const copy = await DuplicateRemoteDesktop(name);
  await loadTunnels();
  return copy as unknown as RemoteDesktop;
}

/** Tries a TCP connection to each remote desktop and records which answered. */
export async function checkRemoteDesktops(ids: string[]): Promise<void> {
  if (!ids.length) return;
  reachability.update((current) => {
    const next = { ...current };
    for (const id of ids) next[id] = "checking";
    return next;
  });
  let result: Record<string, boolean> = {};
  try {
    result = ((await CheckRemoteDesktops(ids)) ?? {}) as Record<string, boolean>;
  } catch (e) {
    console.error("checking remote desktops failed:", e);
  }
  reachability.update((current) => {
    const next = { ...current };
    for (const id of ids) next[id] = result[id] ? "up" : "down";
    return next;
  });
}

export async function previewImportDesktops(path: string): Promise<RemoteDesktop[]> {
  return ((await ImportPreviewRemoteDesktops(path)) || []) as unknown as RemoteDesktop[];
}

export async function importDesktops(path: string, names: string[]): Promise<{ imported: number; skipped: string[] }> {
  const result = await ImportRemoteDesktops(path, names);
  await loadTunnels();
  return { imported: result.imported, skipped: result.skipped ?? [] };
}

export async function connectTunnel(id: string): Promise<void> {
  await ConnectTunnel(id);
}

export async function disconnectTunnel(id: string): Promise<void> {
  await requestDisconnect([id]);
}

/**
 * Turns tunnels off. When tools run over their connections, the user is asked
 * first, and disconnecting closes those tools. Returns false when cancelled.
 */
export async function requestDisconnect(ids: string[]): Promise<boolean> {
  if (!ids.length) return true;
  const open = (await GetConnectionTools(ids)) ?? [];
  if (open.length) {
    const names = new Set(open.map((tool) => tunnelName(tool.tunnelId)));
    const accepted = await askConfirm({
      title: `Disconnect ${[...names].join(", ")}?`,
      message: `${open.length === 1 ? "This tool uses" : "These tools use"} the connection and will be closed:`,
      items: open.map((tool) => tool.title),
      confirmLabel: open.length === 1 ? "Disconnect and close it" : "Disconnect and close them",
      danger: true,
    });
    if (!accepted) return false;
  }
  await Promise.all(ids.map((id) => DisconnectTunnel(id).catch((e) => console.warn("disconnect failed:", id, e))));
  return true;
}

function tunnelName(id: string): string {
  return get(tunnels).find((t) => t.id === id)?.name ?? id;
}

export async function setTunnelPinned(id: string, pinned: boolean): Promise<void> {
  await SetTunnelPinned(id, pinned);
  await loadTunnels();
}

export async function connectGroup(group: string): Promise<void> {
  await ConnectGroup(group);
}

export async function disconnectGroup(group: string): Promise<void> {
  // Every member, so failed ones are reset too.
  await requestDisconnect(get(tunnels).filter((t) => t.group === group).map((t) => t.id));
}

export async function addGroup(name: string): Promise<void> {
  await AddGroup(name);
  await loadTunnels();
}

export async function removeGroup(name: string): Promise<void> {
  await RemoveGroup(name);
  await loadTunnels();
}

export function disconnectAll(): void {
  const current = get(statuses);
  void requestDisconnect(get(tunnels).filter((t) => isLive(current[t.id]?.status)).map((t) => t.id));
}

export async function renameGroup(oldName: string, newName: string): Promise<void> {
  await RenameGroup(oldName, newName);
}

export function getStatus(
  statusMap: Record<string, StatusEvent>,
  tunnelId: string
): TunnelStatus {
  return statusMap[tunnelId]?.status ?? "disconnected";
}

export async function selectImportFile(): Promise<string> {
  return await SelectFile();
}

export async function previewImport(path: string): Promise<TunnelConfig[]> {
  return ((await ImportPreview(path)) || []) as unknown as TunnelConfig[];
}

export async function importTunnels(path: string, names: string[]): Promise<number> {
  const count = await ImportTunnels(path, names);
  await loadTunnels();
  return count;
}

/** Exports hosts and remote desktops (by ID). Returns false when cancelled. */
export async function exportTunnels(ids: string[]): Promise<boolean> {
  const path = await SelectSaveFile("tunnels-export");
  if (!path) return false;
  await ExportTunnels(path, ids);
  return true;
}

/** Tool windows pass notify=false: the main window already reports errors. */
export function initEventListeners(notify = true) {
  EventsOn("tunnel:status-changed", (event: StatusEvent) => {
    statuses.update((s) => ({
      ...s,
      [event.tunnelId]: event,
    }));
  });
  EventsOn("tunnel:error", (event: StatusEvent) => {
    if (!notify) return;
    const name = get(tunnels).find((t) => t.id === event.tunnelId)?.name ?? event.tunnelId;
    showToast(`${name}: ${event.error ?? "connection failed"}`, "error", 6000);
  });
  EventsOn("tunnels:changed", () => {
    loadTunnels();
  });
}

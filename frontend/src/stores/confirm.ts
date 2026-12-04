import { get, writable } from "svelte/store";

export interface ConfirmRequest {
  title: string;
  message: string;
  /** Shown as a list under the message. */
  items: string[];
  confirmLabel: string;
  danger: boolean;
  resolve: (accepted: boolean) => void;
}

export const confirmRequest = writable<ConfirmRequest | null>(null);

/**
 * askConfirm shows an in-app dialog. Webviews do not implement window.confirm
 * reliably: on macOS it returns false without showing anything.
 */
export function askConfirm(options: { title: string; message: string; items?: string[]; confirmLabel?: string; danger?: boolean }): Promise<boolean> {
  return new Promise((resolve) => {
    // A newer question (the tray can ask at any time) cancels the open one, so
    // whoever waits for it is not left waiting.
    get(confirmRequest)?.resolve(false);
    confirmRequest.set({
      title: options.title,
      message: options.message,
      items: options.items ?? [],
      confirmLabel: options.confirmLabel ?? "Confirm",
      danger: options.danger ?? false,
      resolve,
    });
  });
}

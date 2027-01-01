"use client";
import { useRef, useState } from "react";
import { apiSend } from "@/lib/api";

// Wallet changes, one at a time per wallet. Each failure stays until it is dismissed
// or a later change to that wallet works.
export function useWalletActions(reload: () => void) {
  const running = useRef(new Set<string>());
  const [busy, setBusy] = useState<string[]>([]);
  const [problems, setProblems] = useState<Record<string, string>>({});
  const [done, setDone] = useState<string | null>(null);
  const dismiss = (key: string) => setProblems(({ [key]: _, ...rest }) => rest);
  const act = async (key: string, name: string, path: string, method: string, body: unknown, ok: string) => {
    if (running.current.has(key)) return false;
    running.current.add(key);
    setBusy([...running.current]);
    setDone(null);
    try {
      await apiSend(path, method, body);
      dismiss(key);
      setDone(ok);
      return true;
    } catch (e) {
      setProblems((p) => ({ ...p, [key]: `Could not confirm the change to ${name}: ${(e as Error).message}. Check its status below before trying again.` }));
      return false;
    } finally {
      running.current.delete(key);
      setBusy([...running.current]);
      reload();
    }
  };
  const setStatus = (address: string, name: string, status: "live" | "bench") =>
    act(address, name, `wallets/${address}/status`, "POST", { status }, status === "live" ? `${name} is now live.` : `${name} is back to watching.`);
  const remove = (address: string, name: string) => act(address, name, `wallets/${address}`, "DELETE", undefined, `${name} removed.`);
  const add = (address: string, label = "") => act(address, label || "this wallet", "wallets", "POST", { address, label }, `${label || "Wallet"} added.`);
  return { busy, problems, dismiss, done, clearDone: () => setDone(null), setStatus, remove, add };
}

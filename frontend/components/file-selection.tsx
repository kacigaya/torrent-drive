"use client";

import { useEffect, useId, useState, type FormEvent } from "react";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Dialog, DialogClose, DialogDescription, DialogFooter, DialogHeader, DialogPanel, DialogPopup, DialogTitle } from "@/components/ui/dialog";
import { Empty, EmptyContent, EmptyDescription, EmptyHeader, EmptyTitle } from "@/components/ui/empty";
import { Skeleton } from "@/components/ui/skeleton";
import { toastManager } from "@/components/ui/toast";
import { api, bytes, message, parseFiles, type TorrentFile } from "@/lib/transfers";

const ROW = "flex items-start gap-3 rounded-md px-2 py-2 text-sm hover:bg-accent/50 has-focus-visible:ring-2 has-focus-visible:ring-ring has-disabled:opacity-64";
const CHECKBOX = "mt-0.5 size-4 shrink-0 accent-brand outline-none";

function SelectionForm({ id, starts, reload, close }: { id: string; starts: boolean; reload: () => Promise<void>; close: () => void }) {
  const formId = useId();
  const [files, setFiles] = useState<TorrentFile[] | null>(null);
  const [loadError, setLoadError] = useState("");
  const [error, setError] = useState("");
  const [attempt, setAttempt] = useState(0);
  const [pending, setPending] = useState(false);
  const path = `/jobs/${encodeURIComponent(id)}/files`;
  useEffect(() => {
    const controller = new AbortController();
    setLoadError("");
    api(path, undefined, controller.signal).then(parseFiles).then(setFiles)
      .catch(failure => { if (!controller.signal.aborted) setLoadError(message(failure)); });
    return () => controller.abort();
  }, [path, attempt]);
  const selected = files?.filter(file => file.selected) ?? [];
  const all = files !== null && selected.length === files.length;
  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault(); if (pending || !files) return;
    setPending(true); setError("");
    try {
      await api(path, { selected: files.flatMap((file, index) => file.selected ? [index] : []) });
      await reload();
      toastManager.add({ type: "success", title: starts ? "Transfer queued" : "File selection saved" });
      close();
    } catch (failure) { setError(message(failure)); setPending(false); }
  }
  return <>
    <DialogHeader>
      <DialogTitle>Choose files</DialogTitle>
      <DialogDescription>Only the selected files go to Google Drive.</DialogDescription>
    </DialogHeader>
    <DialogPanel>
      {loadError
        ? <Empty className="py-8"><EmptyHeader><EmptyTitle>The file list did not load</EmptyTitle><EmptyDescription>{loadError}</EmptyDescription></EmptyHeader><EmptyContent><Button variant="outline" size="sm" onClick={() => setAttempt(attempt + 1)}>Try again</Button></EmptyContent></Empty>
        : !files
          ? <div className="grid gap-1" role="status" aria-label="Loading the file list">{[0, 1, 2, 3].map(index => <Skeleton key={index} className="h-9 rounded-md" />)}</div>
          : <form id={formId} onSubmit={save} aria-busy={pending}>
              <label className={`${ROW} border-b font-medium`}>
                <input type="checkbox" className={CHECKBOX} checked={all} ref={node => { if (node) node.indeterminate = !all && selected.length > 0; }} onChange={() => setFiles(files.map(file => ({ ...file, selected: file.verified || !all })))} />
                <span className="flex-1">All files</span>
                <span className="text-muted-foreground tabular-nums">{bytes(files.reduce((sum, file) => sum + file.size, 0))}</span>
              </label>
              <ul className="mt-1" aria-label="Files">
                {files.map((file, index) => {
                  const parts = file.path.split("/");
                  const folder = parts.slice(1, -1).join("/");
                  return <li key={index} className="[contain-intrinsic-size:auto_2.25rem] [content-visibility:auto]">
                  <label className={ROW}>
                    <input type="checkbox" className={CHECKBOX} checked={file.selected} disabled={file.verified} onChange={event => setFiles(files.with(index, { ...file, selected: event.target.checked }))} />
                    <span className="min-w-0 flex-1 break-words">{folder && <span className="block text-muted-foreground text-xs">{folder}</span>}{parts.at(-1)}</span>
                    <span className="shrink-0 text-muted-foreground tabular-nums">{file.verified ? "In Drive" : bytes(file.size)}</span>
                  </label>
                </li>;
                })}
              </ul>
            </form>}
    </DialogPanel>
    {error && <div className="px-6 py-3"><Alert variant="error"><AlertDescription><p className="first-letter:uppercase">{error}</p></AlertDescription></Alert></div>}
    <DialogFooter className="sm:items-center">
      {files && <p className="text-muted-foreground text-sm tabular-nums sm:me-auto" aria-live="polite">{selected.length} of {files.length} · {bytes(selected.reduce((sum, file) => sum + file.size, 0))}</p>}
      <DialogClose render={<Button type="button" variant="ghost" />}>Cancel</DialogClose>
      <Button type="submit" form={formId} loading={pending} disabled={!selected.length}>{starts ? "Start transfer" : "Save selection"}</Button>
    </DialogFooter>
  </>;
}

export function FileSelection({ open, onOpenChange, id, starts, reload }: { open: boolean; onOpenChange: (open: boolean) => void; id: string; starts: boolean; reload: () => Promise<void> }) {
  return <Dialog open={open} onOpenChange={onOpenChange}>
    <DialogPopup className="sm:max-w-xl"><SelectionForm key={id} id={id} starts={starts} reload={reload} close={() => onOpenChange(false)} /></DialogPopup>
  </Dialog>;
}

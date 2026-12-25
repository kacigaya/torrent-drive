"use client";

import { Fragment, useEffect, useState, type FormEvent } from "react";
import { ChevronRightIcon, FolderIcon } from "lucide-react";
import { Breadcrumb, BreadcrumbItem, BreadcrumbLink, BreadcrumbList, BreadcrumbPage, BreadcrumbSeparator } from "@/components/ui/breadcrumb";
import { Button } from "@/components/ui/button";
import { Collapsible, CollapsiblePanel, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Dialog, DialogClose, DialogDescription, DialogFooter, DialogHeader, DialogPanel, DialogPopup, DialogTitle } from "@/components/ui/dialog";
import { Empty, EmptyContent, EmptyDescription, EmptyHeader, EmptyTitle } from "@/components/ui/empty";
import { Field, FieldError, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Skeleton } from "@/components/ui/skeleton";
import { api, folderID, message, parseFolders, type Folder } from "@/lib/transfers";

export function FolderPicker({ open, onOpenChange, choose }: { open: boolean; onOpenChange: (open: boolean) => void; choose: (folder: Folder, name: string) => void }) {
  const [trail, setTrail] = useState<Folder[]>([{ id: "root", name: "My Drive" }]);
  const [data, setData] = useState<{ files: Folder[]; loading: boolean; error: string; truncated: boolean }>({ files: [], loading: true, error: "", truncated: false });
  const [attempt, setAttempt] = useState(0);
  const [pasted, setPasted] = useState("");
  const [pasteError, setPasteError] = useState("");
  const current = trail[trail.length - 1];
  useEffect(() => {
    if (!open) return;
    const controller = new AbortController();
    setData({ files: [], loading: true, error: "", truncated: false });
    api(`/folders?parent=${encodeURIComponent(current.id)}`, undefined, controller.signal).then(parseFolders).then(result => {
      setData({ ...result, loading: false, error: "" });
    }).catch(error => { if (!controller.signal.aborted) setData({ files: [], loading: false, error: message(error), truncated: false }); });
    return () => controller.abort();
  }, [open, current.id, attempt]);
  function submitPasted(event: FormEvent<HTMLFormElement>) {
    event.preventDefault(); event.stopPropagation();
    const id = folderID(pasted);
    if (!id) { setPasteError("Enter a Drive folder URL or folder ID."); return; }
    choose({ id, name: "Selected Drive folder" }, "Selected Drive folder");
  }
  return <Dialog open={open} onOpenChange={onOpenChange}>
    <DialogPopup className="sm:max-w-lg">
      <DialogHeader>
        <DialogTitle>Choose a Drive folder</DialogTitle>
        <DialogDescription>Open a folder, then save there.</DialogDescription>
      </DialogHeader>
      <DialogPanel className="grid gap-3">
        <Breadcrumb>
          <BreadcrumbList>
            {trail.map((folder, index) => index === trail.length - 1
              ? <BreadcrumbItem key={folder.id}><BreadcrumbPage>{folder.name}</BreadcrumbPage></BreadcrumbItem>
              : <Fragment key={folder.id}><BreadcrumbItem><BreadcrumbLink render={<button type="button" onClick={() => setTrail(trail.slice(0, index + 1))} />}>{folder.name}</BreadcrumbLink></BreadcrumbItem><BreadcrumbSeparator /></Fragment>)}
          </BreadcrumbList>
        </Breadcrumb>
        <div className="min-h-48 rounded-lg border" aria-busy={data.loading}>
          {data.loading
            ? <div className="grid gap-1 p-1" role="status" aria-label="Loading Drive folders">{[0, 1, 2, 3].map(index => <Skeleton key={index} className="h-9 rounded-md" />)}</div>
            : data.error
              ? <Empty className="py-8"><EmptyHeader><EmptyTitle>Drive folders did not load</EmptyTitle><EmptyDescription>{data.error}</EmptyDescription></EmptyHeader><EmptyContent><Button variant="outline" size="sm" onClick={() => setAttempt(attempt + 1)}>Try again</Button></EmptyContent></Empty>
              : data.files.length
                ? <ul className="grid grid-cols-1 gap-0.5 p-1">{data.files.map(folder => <li key={folder.id} className="min-w-0">
                    <Button variant="ghost" className="w-full min-w-0 justify-start font-normal" title={folder.name} onClick={() => setTrail([...trail, folder])}><FolderIcon aria-hidden="true" className="text-muted-foreground" /><span className="min-w-0 flex-1 truncate text-left">{folder.name}</span><ChevronRightIcon aria-hidden="true" className="text-muted-foreground" /></Button>
                  </li>)}</ul>
                : <Empty className="py-8"><EmptyHeader><EmptyTitle>No subfolders</EmptyTitle><EmptyDescription>Save to {current.name}, or go back.</EmptyDescription></EmptyHeader></Empty>}
        </div>
        {data.truncated && <p className="text-muted-foreground text-xs">Showing the first 1,000 folders. Paste a folder URL if yours is missing.</p>}
        <Collapsible>
          <CollapsibleTrigger className="group flex min-h-8 items-center gap-1 rounded-md text-muted-foreground text-sm outline-none hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring">
            <ChevronRightIcon aria-hidden="true" className="size-4 transition-transform group-data-panel-open:rotate-90 motion-reduce:transition-none" />Paste a folder URL
          </CollapsibleTrigger>
          <CollapsiblePanel>
            <form onSubmit={submitPasted} noValidate className="mt-2 flex items-start gap-2">
              <Field invalid={Boolean(pasteError)} className="flex-1">
                <FieldLabel className="sr-only">Folder URL or ID</FieldLabel>
                <Input value={pasted} onChange={event => { setPasted(event.target.value); setPasteError(""); }} placeholder="https://drive.google.com/drive/folders/…" autoComplete="off" spellCheck={false} className="font-mono" />
                {pasteError && <FieldError match>{pasteError}</FieldError>}
              </Field>
              <Button type="submit" variant="outline">Use URL</Button>
            </form>
          </CollapsiblePanel>
        </Collapsible>
      </DialogPanel>
      <DialogFooter>
        <DialogClose render={<Button variant="ghost" />}>Cancel</DialogClose>
        <Button disabled={current.id === "root" || data.loading} onClick={() => choose(current, trail.slice(1).map(f => f.name).join(" / "))}>
          {current.id === "root" ? "Open a folder first" : `Save to ${current.name}`}
        </Button>
      </DialogFooter>
    </DialogPopup>
  </Dialog>;
}

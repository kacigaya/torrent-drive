"use client";

import { useId, useRef, useState, type FormEvent } from "react";
import { ExternalLinkIcon, FolderIcon, PlusIcon, XIcon } from "lucide-react";
import { FolderPicker } from "@/components/folder-picker";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Dialog, DialogClose, DialogDescription, DialogFooter, DialogHeader, DialogPanel, DialogPopup, DialogTitle } from "@/components/ui/dialog";
import { Field, FieldDescription, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { RadioGroupPrimitive, RadioPrimitive } from "@/components/ui/radio-group";
import { SegmentedControl, SegmentedControlItem } from "@/components/ui/segmented-control";
import { Separator } from "@/components/ui/separator";
import { Switch } from "@/components/ui/switch";
import { toastManager } from "@/components/ui/toast";
import { api, message, parseSignIn, type Settings } from "@/lib/transfers";

const OAUTH_GUIDE = "https://kacigaya.github.io/torrent-drive/docs/getting-started/google-oauth/";
const ARR_GUIDE = "https://kacigaya.github.io/torrent-drive/docs/user-guide/radarr-sonarr/";
const GUIDE_LINK = "font-medium text-brand underline-offset-4 hover:underline";

type Category = { key: number; name: string; folder: string; path: string };

function Guide({ href, children }: { href: string; children: string }) {
  return <a href={href} target="_blank" rel="noopener noreferrer" className={GUIDE_LINK}>{children}<span className="sr-only"> (opens in a new tab)</span></a>;
}

function FolderChoice({ label, folder, choose, clearable = false }: { label: string; folder: string; choose: (id: string) => void; clearable?: boolean }) {
  const id = useId();
  const [picking, setPicking] = useState(false);
  const [name, setName] = useState("");
  return <div className="grid min-w-0 gap-2">
    <span id={id} className="font-medium text-sm/4">{label}</span>
    <div className="flex min-w-0 gap-1">
      <Button type="button" variant="outline" className="min-w-0 flex-1 justify-start font-normal" aria-describedby={id} onClick={() => setPicking(true)}>
        <FolderIcon aria-hidden="true" className="text-muted-foreground" /><span className="min-w-0 truncate">{folder ? name || folder : "Choose a folder"}</span>
      </Button>
      {clearable && folder && <Button type="button" variant="ghost" size="icon" aria-label={`Clear ${label.toLowerCase()}`} onClick={() => { choose(""); setName(""); }}><XIcon aria-hidden="true" /></Button>}
    </div>
    <FolderPicker open={picking} onOpenChange={setPicking} choose={(chosen, path) => { choose(chosen.id); setName(path); setPicking(false); }} />
  </div>;
}

function DriveConnection({ connected, update }: { connected: boolean; update: (settings: unknown) => void }) {
  const [open, setOpen] = useState(!connected);
  const [signIn, setSignIn] = useState("");
  const [address, setAddress] = useState("");
  const [pending, setPending] = useState(false);
  const [error, setError] = useState("");
  const fileRef = useRef<HTMLInputElement>(null);
  async function run(action: () => Promise<void>) {
    setPending(true); setError("");
    try { await action(); } catch (failure) { setError(message(failure)); }
    finally { setPending(false); }
  }
  const start = (file?: File) => run(async () => {
    if (file && file.size > 32 * 1024) throw new Error("Choose the client JSON that you downloaded from Google Cloud.");
    setSignIn(parseSignIn(await api("/drive/connect", { client: file ? await file.text() : "" }))); setAddress("");
  });
  function finish(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    void run(async () => {
      update(await api("/drive/finish", { address: address.trim() }));
      setSignIn(""); setAddress(""); setOpen(false);
      toastManager.add({ type: "success", title: "Google Drive connected" });
    });
  }
  return <section aria-labelledby="settings-drive" className="grid gap-4">
    <div className="flex items-center justify-between gap-3">
      <div className="flex items-center gap-2"><h3 id="settings-drive" className="font-semibold text-sm">Google Drive</h3><Badge variant={connected ? "success" : "warning"}>{connected ? "Connected" : "Not connected"}</Badge></div>
      {connected && <Button type="button" variant="outline" size="sm" aria-expanded={open} onClick={() => { setOpen(!open); setSignIn(""); setError(""); }}>{open ? "Cancel" : "Reconnect"}</Button>}
    </div>
    {open && !signIn && <>
      <p className="text-muted-foreground text-sm text-pretty">{connected ? "Pause running transfers first. Use the same Google account, or unfinished transfers cannot continue." : "Create a Desktop app OAuth client in Google Cloud, then choose its JSON file here."} <Guide href={OAUTH_GUIDE}>Read the guide</Guide></p>
      <input ref={fileRef} type="file" accept=".json,application/json" className="sr-only" tabIndex={-1} aria-hidden="true" onChange={event => { const file = event.target.files?.[0]; event.target.value = ""; if (file) void start(file); }} />
      <div className="flex flex-wrap gap-2">
        {connected && <Button type="button" size="sm" loading={pending} onClick={() => void start()}>Use the saved client</Button>}
        <Button type="button" variant="outline" size="sm" disabled={pending} onClick={() => fileRef.current?.click()}>Choose client file</Button>
      </div>
    </>}
    {open && signIn && <form onSubmit={finish} className="grid gap-4">
      <Button size="sm" className="justify-self-start" render={<a href={signIn} target="_blank" rel="noopener noreferrer" />}><ExternalLinkIcon aria-hidden="true" />Sign in with Google<span className="sr-only"> (opens in a new tab)</span></Button>
      <Field>
        <FieldLabel>Address of the last page</FieldLabel>
        <Input type="text" required value={address} onChange={event => { setAddress(event.target.value); setError(""); }} placeholder="http://127.0.0.1:53682/callback?…" autoComplete="off" spellCheck={false} className="font-mono" />
        <FieldDescription>After you approve access, the browser opens a page that does not load. Copy its full address and paste it here.</FieldDescription>
      </Field>
      <Button type="submit" variant="outline" size="sm" className="justify-self-start" loading={pending}>Finish connection</Button>
    </form>}
    {error && <Alert variant="error"><AlertDescription><p className="first-letter:uppercase">{error}</p></AlertDescription></Alert>}
  </section>;
}

function SettingsPanel({ settings, update, close }: { settings: Settings; update: (settings: unknown) => void; close: () => void }) {
  const formId = useId();
  const transfersId = useId();
  const arrId = useId();
  const [folder, setFolder] = useState(settings.default_folder);
  const [transfers, setTransfers] = useState(settings.transfers);
  const [download, setDownload] = useState(String(settings.download_rate));
  const [upload, setUpload] = useState(String(settings.upload_rate));
  const [ratio, setRatio] = useState(String(settings.seed_ratio));
  const [link, setLink] = useState(settings.qbittorrent_url);
  const [arr, setArr] = useState(settings.arr !== null);
  const [listen, setListen] = useState(settings.arr?.listen ?? "127.0.0.1:8090");
  const [username, setUsername] = useState(settings.arr?.username ?? "torrent-drive");
  const [password, setPassword] = useState("");
  const [categories, setCategories] = useState<Category[]>(() => Object.entries(settings.arr?.categories ?? { radarr: { folder: "", path: "" }, sonarr: { folder: "", path: "" } }).map(([name, category], key) => ({ key, name, ...category })));
  const nextKey = useRef(categories.length);
  const [pending, setPending] = useState(false);
  const [error, setError] = useState("");
  const change = (key: number, value: Partial<Category>) => setCategories(categories.map(category => category.key === key ? { ...category, ...value } : category));
  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault(); if (pending) return;
    setError("");
    if (arr) {
      const names = categories.map(category => category.name.trim());
      if (!names.length) { setError("Add at least one category for Radarr or Sonarr."); return; }
      if (new Set(names).size < names.length) { setError("Give each category its own name."); return; }
      const missing = categories.find(category => !category.folder);
      if (missing) { setError(`Choose a Drive folder for the ${missing.name || "new"} category.`); return; }
    }
    setPending(true);
    try {
      update(await api("/settings", {
        default_folder: folder, qbittorrent_url: link.trim(), upload_rate: Number(upload), download_rate: Number(download), transfers, seed_ratio: Number(ratio),
        arr: arr ? { listen: listen.trim(), username: username.trim(), password, categories: Object.fromEntries(categories.map(({ name, folder, path }) => [name.trim(), { folder, path: path.trim() }])) } : null,
      }));
      toastManager.add({ type: "success", title: "Settings saved" });
      close();
    } catch (failure) { setError(message(failure)); setPending(false); }
  }
  return <>
    <DialogHeader>
      <DialogTitle>Settings</DialogTitle>
      <DialogDescription>Changes apply when you save. Running transfers continue.</DialogDescription>
    </DialogHeader>
    <DialogPanel className="grid gap-6">
      <DriveConnection connected={settings.drive_connected} update={update} />
      <Separator />
      <form id={formId} onSubmit={save} aria-busy={pending} className="grid min-w-0 gap-6">
        <section aria-labelledby="settings-transfers" className="grid gap-4">
          <h3 id="settings-transfers" className="font-semibold text-sm">Transfers</h3>
          <FolderChoice label="Default folder" folder={folder} choose={setFolder} clearable />
          <div className="grid gap-2">
            <span id={transfersId} className="font-medium text-sm/4">Simultaneous transfers</span>
            <SegmentedControl aria-labelledby={transfersId} className="w-full" render={<RadioGroupPrimitive value={transfers} onValueChange={value => setTransfers(Number(value))} />}>
              {[1, 2, 3].map(count => <SegmentedControlItem key={count} className="grow" render={<RadioPrimitive.Root value={count} />}>{count}</SegmentedControlItem>)}
            </SegmentedControl>
          </div>
          <div className="grid gap-4 sm:grid-cols-2">
            <Field>
              <FieldLabel>Download limit (KiB/s)</FieldLabel>
              <Input type="number" inputMode="numeric" required min={256} max={16384} step={1} value={download} onChange={event => setDownload(event.target.value)} className="tabular-nums" />
              <FieldDescription>For each transfer, from 256 to 16384.</FieldDescription>
            </Field>
            <Field>
              <FieldLabel>Upload limit (KiB/s)</FieldLabel>
              <Input type="number" inputMode="numeric" required min={0} max={16384} step={1} value={upload} onChange={event => setUpload(event.target.value)} className="tabular-nums" />
              <FieldDescription>For all peers, up to 16384. 0 stops all seeding.</FieldDescription>
            </Field>
            <Field>
              <FieldLabel>Ratio limit</FieldLabel>
              <Input type="number" inputMode="decimal" required min={0} max={100} step="any" value={ratio} onChange={event => setRatio(event.target.value)} className="tabular-nums" />
              <FieldDescription>Seeding stops when the sent data reaches this many times the transfer size. 0 means no limit.</FieldDescription>
            </Field>
          </div>
        </section>
        <Separator />
        <section aria-labelledby="settings-arr" className="grid gap-4">
          <div className="flex items-start justify-between gap-4">
            <div className="grid gap-1">
              <h3 id="settings-arr" className="font-semibold text-sm"><Label htmlFor={arrId}>Radarr and Sonarr</Label></h3>
              <p className="text-muted-foreground text-xs text-pretty">Lets them use Torrent Drive as a qBittorrent download client. If you turn this off, the saved password is deleted. <Guide href={ARR_GUIDE}>Read the guide</Guide></p>
            </div>
            <Switch id={arrId} checked={arr} onCheckedChange={setArr} />
          </div>
          {arr && <>
            {settings.arr && !settings.arr_listening && <Alert variant="warning"><AlertDescription>The worker cannot listen on {settings.arr.listen}. It tries again every 15 seconds.</AlertDescription></Alert>}
            <Field>
              <FieldLabel>Listen address</FieldLabel>
              <Input type="text" required value={listen} onChange={event => setListen(event.target.value)} autoComplete="off" spellCheck={false} className="font-mono" />
              <FieldDescription>An IP address and port that Radarr and Sonarr can reach. Keep it on a private network.</FieldDescription>
            </Field>
            <div className="grid gap-4 sm:grid-cols-2">
              <Field>
                <FieldLabel>Username</FieldLabel>
                <Input type="text" required value={username} onChange={event => setUsername(event.target.value)} autoComplete="off" spellCheck={false} />
              </Field>
              <Field>
                <FieldLabel>Password</FieldLabel>
                <Input type="password" required={!settings.arr} minLength={16} value={password} onChange={event => setPassword(event.target.value)} placeholder={settings.arr ? "Unchanged" : ""} autoComplete="new-password" />
                <FieldDescription>At least 16 characters.</FieldDescription>
              </Field>
            </div>
            <ul className="grid gap-3" aria-label="Categories">
              {categories.map(category => <li key={category.key} className="grid min-w-0 gap-4 rounded-lg border p-3">
                <div className="flex items-end gap-1">
                  <Field className="flex-1">
                    <FieldLabel>Category</FieldLabel>
                    <Input type="text" required value={category.name} onChange={event => change(category.key, { name: event.target.value })} autoComplete="off" spellCheck={false} />
                  </Field>
                  <Button type="button" variant="ghost" size="icon" aria-label={`Remove ${category.name || "new"} category`} onClick={() => setCategories(categories.filter(other => other.key !== category.key))}><XIcon aria-hidden="true" /></Button>
                </div>
                <FolderChoice label="Drive folder" folder={category.folder} choose={id => change(category.key, { folder: id })} />
                <Field>
                  <FieldLabel>Same folder in the app</FieldLabel>
                  <Input type="text" required pattern="/.+" title="An absolute path, such as /data/Downloads/radarr" value={category.path} onChange={event => change(category.key, { path: event.target.value })} placeholder="/data/Downloads/radarr" autoComplete="off" spellCheck={false} className="font-mono" />
                </Field>
              </li>)}
            </ul>
            <Button type="button" variant="outline" size="sm" className="justify-self-start" onClick={() => setCategories([...categories, { key: nextKey.current++, name: "", folder: "", path: "" }])}><PlusIcon aria-hidden="true" />Add category</Button>
          </>}
        </section>
        <Separator />
        <Field>
          <FieldLabel>qBittorrent dashboard link</FieldLabel>
          <Input type="url" value={link} onChange={event => setLink(event.target.value)} placeholder="https://qbittorrent.example.com" autoComplete="off" spellCheck={false} className="font-mono" />
          <FieldDescription>Optional. Adds a link to the page footer.</FieldDescription>
        </Field>
      </form>
    </DialogPanel>
    {error && <div className="px-6 py-3"><Alert variant="error"><AlertDescription><p className="first-letter:uppercase">{error}</p></AlertDescription></Alert></div>}
    <DialogFooter>
      <DialogClose render={<Button type="button" variant="ghost" />}>Cancel</DialogClose>
      <Button type="submit" form={formId} loading={pending}>Save settings</Button>
    </DialogFooter>
  </>;
}

export function SettingsDialog({ open, onOpenChange, settings, update }: { open: boolean; onOpenChange: (open: boolean) => void; settings: Settings; update: (settings: unknown) => void }) {
  return <Dialog open={open} onOpenChange={onOpenChange}>
    <DialogPopup className="sm:max-w-xl"><SettingsPanel settings={settings} update={update} close={() => onOpenChange(false)} /></DialogPopup>
  </Dialog>;
}

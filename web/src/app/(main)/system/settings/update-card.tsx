"use client";

import * as React from "react";

import {
  CheckCircle2Icon,
  DownloadIcon,
  ExternalLinkIcon,
  RefreshCwIcon,
  RotateCcwIcon,
  TriangleAlertIcon,
} from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Progress } from "@/components/ui/progress";
import { t } from "@/i18n";
import { api, openSSE } from "@/lib/api";
import type { UpdateCheck, UpdateProgress } from "@/lib/types";

/** How long to wait for the new version to come up. An upgrade takes three
 *  process starts (stage -> swap -> new version), each taking seconds; three
 *  minutes covers slow disks and Docker container recreation. */
const RESTART_TIMEOUT_MS = 180_000;

function humanSize(n?: number): string {
  if (!n || n <= 0) return "";
  const units = ["B", "KB", "MB", "GB"];
  let v = n;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v.toFixed(i === 0 ? 0 : 1)} ${units[i]}`;
}

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

export function UpdateCard() {
  const [info, setInfo] = React.useState<UpdateCheck | null>(null);
  const [checking, setChecking] = React.useState(true);
  const [progress, setProgress] = React.useState<UpdateProgress | null>(null);
  // Kept separate from progress: once staging completes the process exits and
  // the SSE stream drops, so switch to polling /api/health.
  const [restarting, setRestarting] = React.useState(false);
  const [busy, setBusy] = React.useState(false);

  // quiet also decides whether to bypass the backend cache: the automatic
  // check when entering the page uses the cache, while an explicit "Check for
  // updates" forces a fresh lookup so a just-published release appears without
  // waiting for the cache to expire.
  const check = React.useCallback((quiet = false) => {
    setChecking(true);
    api
      .checkUpdate(!quiet)
      .then((r) => {
        setInfo(r);
        if (!quiet) {
          if (r.error) toast.error(t("Update check failed: {error}", { error: r.error }));
          else if (r.has_update) toast.success(t("New version {version} available", { version: r.latest ?? "" }));
          else if (r.comparable) toast.success(t("You are already on the latest version"));
        }
      })
      .catch((e) => {
        if (!quiet) toast.error(t("Update check failed: {error}", { error: (e as Error).message }));
      })
      .finally(() => setChecking(false));
  }, []);

  React.useEffect(() => {
    check(true);
  }, [check]);

  // Poll authenticated /api/health until the version changes.
  //
  // The test must be "version changed", not "server is reachable": during a
  // swap the old version briefly starts once more (only to install artex.new
  // and immediately exit), so checking connectivity alone would report a false
  // success.
  const waitForNewVersion = React.useCallback(async (fromVersion: string) => {
    setRestarting(true);
    const deadline = Date.now() + RESTART_TIMEOUT_MS;
    while (Date.now() < deadline) {
      await sleep(2000);
      try {
        const r = await api.health();
        if (r.version && r.version !== fromVersion) {
          toast.success(t("Updated to {version}, reloading the page", { version: r.version }));
          await sleep(800);
          window.location.reload();
          return;
        }
      } catch {
        // Unreachable during the restart window is expected; keep polling.
      }
    }
    setRestarting(false);
    toast.error(
      t(
        "Timed out waiting for the service to restart. Check the backend logs, or confirm ARTEX is started via start.sh / start.bat.",
      ),
    );
  }, []);

  // Subscribe to update progress. openSSE sends the session token in the
  // Authorization header; a native EventSource cannot set headers.
  const openStream = React.useCallback(
    (fromVersion: string) => {
      const es = openSSE("/api/update/stream");
      es.onmessage = (ev) => {
        let p: UpdateProgress;
        try {
          p = JSON.parse(ev.data) as UpdateProgress;
        } catch {
          return;
        }
        setProgress(p);
        if (p.phase === "failed") {
          es.close();
          setBusy(false);
          toast.error(t("Update failed: {error}", { error: p.error || p.message }));
          return;
        }
        if (p.phase === "staged") {
          es.close();
          void waitForNewVersion(fromVersion);
        }
      };
      es.onerror = () => {
        // The process exits when staging finishes, so the SSE drop is expected.
        // Once waitForNewVersion is running, the /api/health poll decides.
        es.close();
      };
      return es;
    },
    [waitForNewVersion],
  );

  const doUpdate = () => {
    if (!info) return;
    const from = info.current;
    const confirmText =
      t("Update to {version}?", { version: info.latest ?? "" }) +
      "\n\n" +
      t("The update restarts the program and interrupts running tasks.") +
      (info.mode === "docker"
        ? "\n\n" +
          t(
            "Note: updating inside a container replaces only the binary, not the toolchain (playwright, nmap, ...) in the image. If the new version needs new tools, use docker compose pull instead.",
          )
        : "");
    if (!window.confirm(confirmText)) return;

    setBusy(true);
    setProgress({ phase: "downloading", percent: 0, message: t("Preparing…") });
    const es = openStream(from);
    api.applyUpdate().catch((e) => {
      es.close();
      setBusy(false);
      setProgress(null);
      toast.error(t("Failed to start update: {error}", { error: (e as Error).message }));
    });
  };

  const doRollback = () => {
    if (!info) return;
    const confirmText =
      t("Roll back to the previous version?") +
      "\n\n" +
      t("The program will restart and running tasks will be interrupted.") +
      "\n" +
      t(
        "Note: the database schema is not reverted; the old version may not understand data written by the new version.",
      );
    if (!window.confirm(confirmText)) return;
    const from = info.current;
    setBusy(true);
    api
      .rollbackUpdate()
      .then(() => {
        toast.success(t("Switched to the previous version, restarting…"));
        void waitForNewVersion(from);
      })
      .catch((e) => {
        setBusy(false);
        toast.error(t("Rollback failed: {error}", { error: (e as Error).message }));
      });
  };

  const phase = progress?.phase;
  const showProgress = busy || restarting;
  // Only the download phase has a real percentage (from Content-Length).
  // Verify/extract/waiting-for-restart have unknown duration, so fill the bar
  // and pulse it to mean "busy but no reliable ETA".
  const downloading = !restarting && phase === "downloading";
  const pct = downloading ? Math.max(progress?.percent ?? 0, 0) : 100;

  return (
    // The settings page is a multi-column masonry layout; the card owns its row
    // spacing and avoids breaking across columns (see page.tsx).
    <Card className="mb-4 break-inside-avoid md:mb-6">
      <CardHeader>
        <CardTitle className="flex items-center gap-2 text-base">
          <DownloadIcon className="size-4" />
          {t("Version & updates")}
        </CardTitle>
        <CardDescription>
          {t(
            "Check for and install new versions from GitHub. Updating restarts the program and interrupts running tasks.",
          )}
        </CardDescription>
      </CardHeader>
      <CardContent className="space-y-4">
        <div className="flex flex-wrap items-center gap-2 text-sm">
          <span className="text-muted-foreground">{t("Current version")}</span>
          <Badge variant="secondary" className="font-mono">
            {info?.current ?? "…"}
          </Badge>
          {info && (
            <>
              <Badge variant="outline" className="font-mono">
                {info.os}/{info.arch}
              </Badge>
              <Badge variant="outline">{info.mode === "docker" ? t("Docker") : t("Standalone binary")}</Badge>
            </>
          )}
          {info?.latest && (
            <>
              <span className="text-muted-foreground">{t("Latest version")}</span>
              <Badge variant={info.has_update ? "default" : "secondary"} className="font-mono">
                {info.latest}
              </Badge>
            </>
          )}
          {info?.html_url && (
            <a
              href={info.html_url}
              target="_blank"
              rel="noreferrer"
              className="inline-flex items-center gap-1 text-xs text-muted-foreground underline-offset-4 hover:underline"
            >
              {t("Release notes")} <ExternalLinkIcon className="size-3" />
            </a>
          )}
        </div>

        {info?.boot_notice && (
          <p className="flex items-start gap-2 rounded-md border border-amber-500/40 bg-amber-500/10 p-2 text-xs text-amber-700 dark:text-amber-400">
            <TriangleAlertIcon className="mt-0.5 size-3.5 shrink-0" />
            {info.boot_notice}
          </p>
        )}

        {info?.error && (
          <p className="flex items-start gap-2 rounded-md border border-destructive/40 bg-destructive/10 p-2 text-xs text-destructive">
            <TriangleAlertIcon className="mt-0.5 size-3.5 shrink-0" />
            <span>
              {t("Cannot reach GitHub: {error}", { error: info.error })}{" "}
              {t("Configure the global proxy above and try again.")}
            </span>
          </p>
        )}

        {info && !info.comparable && info.reason && <p className="text-xs text-muted-foreground">{info.reason}</p>}

        {info?.has_update && info.asset_available === false && (
          <p className="flex items-start gap-2 rounded-md border border-destructive/40 bg-destructive/10 p-2 text-xs text-destructive">
            <TriangleAlertIcon className="mt-0.5 size-3.5 shrink-0" />
            {t("{version} has no release archive for {os}/{arch} (missing {asset}); automatic update is unavailable.", {
              version: info.latest ?? "",
              os: info.os,
              arch: info.arch,
              asset: info.asset ?? "",
            })}
          </p>
        )}

        {info?.has_update && info.asset_available !== false && (
          <p className="text-xs text-muted-foreground">
            {t("Will download {asset}", { asset: info.asset ?? "" })}
            {info.size ? ` (${humanSize(info.size)})` : ""}.{" "}
            {t("SHA256 is verified and smoke-tested before replacing; the current version is kept on failure.")}
          </p>
        )}

        {info && !info.has_update && info.comparable && !info.error && (
          <p className="flex items-center gap-2 text-xs text-muted-foreground">
            <CheckCircle2Icon className="size-3.5 text-emerald-600" />
            {t("You are already on the latest version.")}
          </p>
        )}

        {info?.mode === "docker" && info.has_update && (
          <p className="text-xs text-muted-foreground">
            {t(
              "Updating under Docker replaces only the binary and does not update the toolchain (playwright, nmap, ...) in the image. Recreating the container reverts to the version baked into the image. To upgrade the image too, run:",
            )}{" "}
            <span className="font-mono">docker compose pull artex &amp;&amp; docker compose up -d artex</span>.
          </p>
        )}

        {showProgress && (
          <div className="space-y-1.5">
            <Progress value={pct} className={downloading ? undefined : "animate-pulse"} />
            <p className="text-xs text-muted-foreground">
              {restarting
                ? t("Restarting and applying the new version, please wait (the page will refresh automatically)…")
                : progress?.message}
            </p>
          </div>
        )}

        <div className="flex flex-wrap gap-2">
          <Button variant="outline" size="sm" onClick={() => check(false)} disabled={checking || busy || restarting}>
            <RefreshCwIcon className={checking ? "size-4 animate-spin" : "size-4"} />
            {t("Check for updates")}
          </Button>
          <Button
            size="sm"
            onClick={doUpdate}
            disabled={busy || restarting || !info?.has_update || info?.asset_available === false}
          >
            <DownloadIcon className="size-4" />
            {info?.has_update ? t("Update to {version}", { version: info.latest ?? "" }) : t("Update now")}
          </Button>
          {info?.has_backup && (
            <Button variant="ghost" size="sm" onClick={doRollback} disabled={busy || restarting}>
              <RotateCcwIcon className="size-4" />
              {t("Roll back to previous version")}
            </Button>
          )}
        </div>

        <p className="text-xs text-muted-foreground">
          {t(
            "One-click update relies on the supervisor script to restart the program. Start ARTEX via start.sh (or start.bat on Windows); when running artex directly, the process will not be relaunched after exit.",
          )}
        </p>
      </CardContent>
    </Card>
  );
}

import RFB from "@novnc/novnc";
import { useQuery } from "@tanstack/react-query";
import { ArrowLeftRight, ExternalLink, Keyboard, Plug, RefreshCw, Unplug } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { api, screenStreamURL } from "../api";
import { useI18n } from "../i18n";
import { Badge, Button, Card, Empty, Spinner } from "../ui";

type ScreenState = "checking" | "busy" | "connecting" | "connected" | "closed" | "replaced" | "unavailable";

// ScreenConsole shows a running VM's screen (VNC through the API) and takes its keyboard and mouse.
export function ScreenConsole({
  projectId,
  vmId,
  running,
  standalone,
}: {
  projectId: string;
  vmId: string;
  running: boolean;
  standalone?: boolean;
}) {
  const { t } = useI18n();
  const hostRef = useRef<HTMLDivElement>(null);
  const rfbRef = useRef<RFB | null>(null);
  const [state, setState] = useState<ScreenState>("checking");

  const capability = useQuery({
    queryKey: ["console", projectId, vmId],
    queryFn: () => api.console(projectId, vmId),
    enabled: running,
    staleTime: 0,
    gcTime: 0,
    refetchOnWindowFocus: false,
  });

  const disconnect = useCallback(() => {
    const rfb = rfbRef.current;
    rfbRef.current = null;
    rfb?.disconnect();
    setState("closed");
  }, []);

  const connect = useCallback(() => {
    const host = hostRef.current;
    if (!host) {
      return;
    }
    rfbRef.current?.disconnect();
    host.replaceChildren();
    setState("connecting");
    const rfb = new RFB(host, screenStreamURL(projectId, vmId));
    rfb.scaleViewport = true; // a screen larger than the card is shown smaller, not scrolled
    rfb.resizeSession = false;
    rfb.focusOnClick = true;
    rfbRef.current = rfb;
    rfb.addEventListener("connect", () => {
      if (rfbRef.current === rfb) {
        setState("connected");
        rfb.focus();
      }
    });
    rfb.addEventListener("disconnect", () => {
      if (rfbRef.current !== rfb) {
        return; // a newer connection replaced this one, or the user disconnected
      }
      rfbRef.current = null;
      // noVNC does not pass the close code on, so why the screen went is asked again: another session took it,
      // or the VM no longer runs.
      setState("closed");
      void api
        .console(projectId, vmId)
        .then((now) => {
          if (rfbRef.current !== null) {
            return;
          }
          if (!now.available) {
            setState("unavailable");
          } else if (now.screenInUse) {
            setState("replaced");
          }
        })
        .catch(() => undefined);
    });
  }, [projectId, vmId]);

  // Connect once per run of the VM unless someone else has the screen: taking it over is the user's call.
  const autoConnected = useRef(false);
  const runSeenAt = useRef(Date.now());
  useEffect(() => {
    if (!running) {
      rfbRef.current?.disconnect();
      rfbRef.current = null;
      autoConnected.current = false;
      runSeenAt.current = Number.POSITIVE_INFINITY;
      setState("unavailable");
      return;
    }
    if (runSeenAt.current === Number.POSITIVE_INFINITY) {
      runSeenAt.current = Date.now();
    }
    if (!capability.data || autoConnected.current || capability.dataUpdatedAt < runSeenAt.current) {
      return;
    }
    autoConnected.current = true;
    if (!capability.data.available) {
      setState("unavailable");
    } else if (capability.data.screenInUse) {
      setState("busy");
    } else {
      connect();
    }
  }, [running, capability.data, capability.dataUpdatedAt, connect]);

  useEffect(
    () => () => {
      rfbRef.current?.disconnect();
      rfbRef.current = null;
    },
    [],
  );

  const badge =
    state === "connected" ? (
      <Badge tone="success" dot>
        {t.consoleConnected}
      </Badge>
    ) : state === "connecting" || state === "checking" ? (
      <Badge tone="info" dot>
        {t.consoleConnecting}
      </Badge>
    ) : state === "busy" ? (
      <Badge tone="warning" dot>
        {t.consoleBusy}
      </Badge>
    ) : state === "replaced" ? (
      <Badge tone="warning" dot>
        {t.screenReplaced}
      </Badge>
    ) : (
      <Badge dot>{t.consoleDisconnected}</Badge>
    );
  const showScreen = state === "connecting" || state === "connected" || state === "closed" || state === "replaced";

  return (
    <Card
      title={
        <span className="row">
          {t.screenTitle} {badge}
        </span>
      }
      actions={
        <>
          <Button
            size="sm"
            icon={Keyboard}
            disabled={state !== "connected"}
            onClick={() => rfbRef.current?.sendCtrlAltDel()}
          >
            {t.screenCtrlAltDel}
          </Button>
          {state === "connected" || state === "connecting" ? (
            <Button size="sm" icon={Unplug} onClick={disconnect}>
              {t.consoleDisconnect}
            </Button>
          ) : (
            <Button size="sm" icon={state === "busy" ? Plug : RefreshCw} disabled={!running} onClick={connect}>
              {state === "closed" || state === "replaced" ? t.consoleReconnect : t.consoleConnect}
            </Button>
          )}
          {!standalone && (
            <Button
              size="sm"
              variant="ghost"
              icon={ExternalLink}
              onClick={() => {
                disconnect();
                window.open(`/console/${projectId}/${vmId}?view=screen`, `screen-${vmId}`, "width=1100,height=800");
              }}
            >
              {t.consoleOpenWindow}
            </Button>
          )}
        </>
      }
      flush
    >
      {state === "busy" && (
        <div className="busy-panel">
          <ArrowLeftRight size={28} color="var(--c-warning)" aria-hidden />
          <strong>{t.consoleBusyTitle}</strong>
          <p>{t.screenBusyBody}</p>
          <Button variant="primary" icon={Plug} onClick={connect}>
            {t.consoleTakeOver}
          </Button>
        </div>
      )}
      {state === "unavailable" && <Empty title={t.consoleUnavailable} />}
      {state === "checking" && <Empty title={<Spinner label={t.loading} />} />}
      <div
        className="screen-host"
        ref={hostRef}
        data-testid="screen"
        style={{ display: showScreen ? "block" : "none" }}
      />
      <div className="screen-notice">
        <a className="muted small" href="/third-party-notices.txt" target="_blank" rel="noreferrer">
          {t.screenNotices}
        </a>
      </div>
    </Card>
  );
}

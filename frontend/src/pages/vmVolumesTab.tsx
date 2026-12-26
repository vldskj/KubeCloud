import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Plus } from "lucide-react";
import { useState } from "react";
import { api } from "../api";
import { Link } from "react-router-dom";
import type { VirtualMachine, Volume } from "../api";
import { projectPath } from "../app/Layout";
import { keys, useVolumes } from "../app/queries";
import { fill, formatBytes } from "../format";
import { useI18n } from "../i18n";
import { AttachVolumeDialog, DetachDialog, MAX_VOLUMES_PER_VM, MountGuide, VolumeStatus } from "./volumeParts";
import { Alert, Badge, Button, Card, Spinner, useConfirm } from "../ui";

// A CD-ROM of a VM installed from an ISO: 0 holds the install ISO, 1 the driver ISO.
export type Cdrom = { index: 0 | 1; name: string; sizeBytes?: number };

// VolumesTab lists a VM's root disk and attached volumes, with where each shows up in the guest.
// rootImport is the root disk's image import progress while it is not done yet.
export function VolumesTab({
  projectId,
  vm,
  rootSize,
  imageName,
  rootImport,
  fromIso,
  cdroms,
  stopped,
}: {
  projectId: string;
  vm: VirtualMachine;
  rootSize: string;
  imageName: string;
  rootImport: string;
  fromIso: boolean;
  cdroms: Cdrom[];
  stopped: boolean;
}) {
  const { t, errorText } = useI18n();
  const queryClient = useQueryClient();
  const confirm = useConfirm();
  const eject = useMutation({
    mutationFn: (index: 0 | 1) => api.ejectCdrom(projectId, vm.id, index),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: keys.vm(projectId, vm.id) });
      void queryClient.invalidateQueries({ queryKey: keys.vms(projectId) });
    },
  });
  async function askEject(cd: Cdrom) {
    const ok = await confirm({
      title: fill(t.volEjectTitle, { name: cd.name }),
      message: fill(t.volEjectConfirm, { name: cd.name, vm: vm.name }),
      confirmLabel: t.volEject,
      cancelLabel: t.cancel,
    });
    if (ok) {
      eject.mutate(cd.index);
    }
  }
  const volumes = useVolumes(projectId);
  const [attaching, setAttaching] = useState(false);
  const [detaching, setDetaching] = useState<Volume | undefined>();
  const attached = (volumes.data ?? []).filter((v) => v.vmId === vm.id);
  const full = attached.length >= MAX_VOLUMES_PER_VM;

  return (
    <div className="stack">
      <Card
        title={
          <span className="row">
            {t.volDisks} <span className="muted">({attached.length + 1 + cdroms.length})</span>
          </span>
        }
        description={t.volDisksHint}
        actions={
          <Button variant="primary" icon={Plus} disabled={full || !volumes.isSuccess} title={full ? t.volLimitReached : undefined} onClick={() => setAttaching(true)}>
            {t.volAttachVolume}
          </Button>
        }
        flush
      >
        {eject.isError && (
          <div style={{ padding: 16 }}>
            <Alert tone="error">{errorText(eject.error)}</Alert>
          </div>
        )}
        {volumes.isError && (
          <div style={{ padding: 16 }}>
            <Alert tone="error">{errorText(volumes.error)}</Alert>
          </div>
        )}
        <div className="table-wrap">
          <table className="table">
            <thead>
              <tr>
                <th>{t.name}</th>
                <th>{t.status}</th>
                <th className="num">{t.volSize}</th>
                <th>{t.volDevicePath}</th>
                <th>
                  <span className="sr-only">{t.actions}</span>
                </th>
              </tr>
            </thead>
            <tbody>
              <tr>
                <td>
                  <strong>{t.volRootDisk}</strong>{" "}
                  <span className="cell-sub">{fromIso ? fill(t.vmIsoInstall, { name: imageName }) : fill(t.volRootImage, { name: imageName })}</span>
                </td>
                <td>
                  {rootImport ? (
                    <Badge tone="info" dot>
                      {t.detailDiskImport} · {rootImport}
                    </Badge>
                  ) : (
                    <Badge>{t.volStatusInUse}</Badge>
                  )}
                </td>
                <td className="num">{rootSize}</td>
                <td className="mono small">/dev/vda</td>
                <td />
              </tr>
              {cdroms.map((cd) => (
                <tr key={`cdrom-${cd.index}`}>
                  <td>
                    <strong>{cd.name}</strong> <span className="cell-sub">{t.volCdrom}</span>
                  </td>
                  <td>
                    <Badge>{t.volCdromAttached}</Badge>
                  </td>
                  <td className="num">{cd.sizeBytes ? formatBytes(cd.sizeBytes) : ""}</td>
                  <td className="mono small">SATA</td>
                  <td className="num">
                    <Button
                      size="sm"
                      variant="ghost"
                      disabled={!stopped || eject.isPending}
                      title={stopped ? undefined : t.makeImageStopFirst}
                      onClick={() => void askEject(cd)}
                    >
                      {t.volEject}
                    </Button>
                  </td>
                </tr>
              ))}
              {attached.map((v) => (
                <tr key={v.id}>
                  <td>
                    <Link to={projectPath(projectId, `volumes/${v.id}`)}>{v.name}</Link>
                  </td>
                  <td>
                    <VolumeStatus volume={v} />
                  </td>
                  <td className="num">{formatBytes(v.sizeBytes)}</td>
                  <td className="mono small" style={{ overflowWrap: "anywhere" }}>
                    {v.devicePath}
                  </td>
                  <td className="num">
                    <Button size="sm" variant="ghost" onClick={() => setDetaching(v)}>
                      {t.volDetach}
                    </Button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
        {volumes.isLoading && (
          <div style={{ padding: 16 }}>
            <Spinner label={t.loading} />
          </div>
        )}
      </Card>

      <MountGuide volumes={attached.filter((v) => v.status === "InUse")} />

      {attaching && <AttachVolumeDialog projectId={projectId} vm={vm} volumes={volumes.data ?? []} onClose={() => setAttaching(false)} />}
      {detaching && <DetachDialog projectId={projectId} volume={detaching} vmName={vm.name} onClose={() => setDetaching(undefined)} />}
    </div>
  );
}

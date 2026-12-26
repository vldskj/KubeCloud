import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { CircleAlert, ImagePlus, Info, Play, RotateCw, Server, Square, Terminal, Trash2, TriangleAlert } from "lucide-react";
import { useState } from "react";
import { Link, useNavigate, useParams } from "react-router-dom";
import { api } from "../api";
import type { VirtualMachineDetail } from "../api";
import { projectPath, useProject } from "../app/Layout";
import { BUSY_REFRESH_MS, isVMBusy, keys, LIST_REFRESH_MS, machineTypeMap, machineTypeName, useAllMachineTypes, useFloatingIPs, useFloatingIPsOn, useImages, useSecurityGroups, useSnapshotsOn, useVPCNetworking } from "../app/queries";
import { fill, formatBytes, formatDateTime, formatRelative } from "../format";
import { statusTone, useI18n } from "../i18n";
import { Alert, Badge, Button, Card, DescriptionList, Empty, PageHeader, Segmented, Spinner, Tabs, useConfirm } from "../ui";
import { AttachToThisDialog, FloatingIPStatus, useDetachFloatingIP } from "./floatingIPParts";
import { SecurityGroupsDialog } from "./securityGroupParts";
import { ScreenConsole } from "./screenConsoleLazy";
import { BootLog, SerialConsole } from "./VMConsole";
import { SnapshotsTab } from "./vmSnapshotsTab";
import { VolumesTab } from "./vmVolumesTab";
import { MakeImageDialog } from "./makeImageDialog";

const tabValues = ["overview", "network", "volumes", "snapshots", "console", "events"] as const;
type ConsoleView = "screen" | "serial";
type Tab = (typeof tabValues)[number];

export function VMDetail() {
  const { t, language, statusText, errorText } = useI18n();
  const { projectId, projectName } = useProject();
  const params = useParams();
  const vmId = params.vmId ?? "";
  // The volumes tab was called disk before volumes existed.
  const tabParam = params.tab === "disk" ? "volumes" : params.tab ?? "";
  const tab: Tab = (tabValues as readonly string[]).includes(tabParam) ? (tabParam as Tab) : "overview";
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const confirm = useConfirm();
  const machineTypes = useAllMachineTypes();
  const images = useImages(projectId);
  const snapshotsOn = useSnapshotsOn();
  const [makingImage, setMakingImage] = useState(false);
  // Unset until the user picks: VMs installed from an ISO open on the screen, others on the serial console.
  const [pickedConsoleView, setConsoleView] = useState<ConsoleView>();
  const detail = useQuery({
    queryKey: keys.vm(projectId, vmId),
    queryFn: () => api.vm(projectId, vmId),
    refetchInterval: (query) => (isVMBusy(query.state.data?.runtimeStatus ?? "") ? BUSY_REFRESH_MS : LIST_REFRESH_MS),
  });

  const refresh = () => {
    void queryClient.invalidateQueries({ queryKey: keys.vm(projectId, vmId) });
    void queryClient.invalidateQueries({ queryKey: keys.vms(projectId) });
  };
  const action = useMutation({
    mutationFn: (kind: "start" | "stop" | "restart" | "delete") => {
      const call = { start: api.startVM, stop: api.stopVM, restart: api.restartVM, delete: api.deleteVM }[kind];
      return call(projectId, vmId);
    },
    onSuccess: (_, kind) => {
      if (kind === "delete") {
        void queryClient.invalidateQueries({ queryKey: keys.vms(projectId) });
        void queryClient.invalidateQueries({ queryKey: keys.securityGroups(projectId) });
        void queryClient.invalidateQueries({ queryKey: keys.floatingIps(projectId) });
        navigate(projectPath(projectId, "vms"));
        return;
      }
      refresh();
    },
  });

  if (detail.isLoading) {
    return <Empty title={<Spinner label={t.loading} />} />;
  }
  if (detail.isError || !detail.data) {
    return (
      <>
        <PageHeader crumbs={[{ label: t.navVMs, to: projectPath(projectId, "vms") }]} title={vmId} />
        <Alert tone="error">{detail.error ? errorText(detail.error) : t.detailNotFound}</Alert>
      </>
    );
  }

  const data = detail.data;
  const events = data.events ?? [];
  const vm = data.virtualMachine;
  const status = data.runtimeStatus || vm.status;
  const running = status === "Running";
  const stopped = status === "Stopped";
  const reverting = status === "Reverting";
  const machineTypeLabel = machineTypeName(vm, machineTypeMap(machineTypes.data), t.vmCustomSize);
  const image = images.data?.find((item) => item.id === vm.imageId);
  const fromIso = image?.format === "iso";
  const imageLabel = fromIso ? fill(t.vmIsoInstall, { name: image.name }) : image?.name ?? vm.imageId;
  const consoleView: ConsoleView = pickedConsoleView ?? (fromIso ? "screen" : "serial");
  const nameOf = (id: string) => images.data?.find((item) => item.id === id)?.name ?? id;
  const cdroms = [
    ...(vm.installIsoAttached ? [{ index: 0 as const, name: nameOf(vm.imageId), sizeBytes: image?.virtualSizeBytes }] : []),
    ...(vm.driverIsoImageId
      ? [{ index: 1 as const, name: nameOf(vm.driverIsoImageId), sizeBytes: images.data?.find((item) => item.id === vm.driverIsoImageId)?.virtualSizeBytes }]
      : []),
  ];
  const setTab = (next: Tab) => navigate(projectPath(projectId, `vms/${vmId}${next === "overview" ? "" : `/${next}`}`), { replace: true });

  async function run(kind: "start" | "stop" | "restart" | "delete") {
    if (kind !== "start") {
      const ok = await confirm({
        title: kind === "delete" ? t.vmDeleteConfirmTitle : kind === "stop" ? t.vmStopConfirmTitle : t.vmRestartConfirmTitle,
        message: fill(kind === "delete" ? t.vmDeleteConfirm : kind === "stop" ? t.vmStopConfirm : t.vmRestartConfirm, {
          names: vm.name,
          name: vm.name,
        }),
        confirmLabel: kind === "delete" ? t.vmDelete : kind === "stop" ? t.vmStop : t.vmRestart,
        cancelLabel: t.cancel,
        danger: kind !== "restart",
      });
      if (!ok) {
        return;
      }
    }
    action.mutate(kind);
  }

  const subnetLabel = data.subnet
    ? `${data.subnet.name} · ${data.subnet.cidr} · ${data.subnet.type === "public" ? t.detailSubnetPublic : t.detailSubnetPrivate}`
    : "";
  const networkLabel = data.network ? `${data.network.name} / ${data.subnet?.name ?? "?"}` : t.vmDefaultNetwork;

  return (
    <>
      <PageHeader
        crumbs={[
          { label: projectName, to: projectPath(projectId) },
          { label: t.navVMs, to: projectPath(projectId, "vms") },
          { label: vm.name },
        ]}
        title={
          <span className="row">
            <Server size={22} aria-hidden /> {vm.name}
          </span>
        }
        badge={
          <Badge tone={statusTone(status)} dot>
            {statusText(status)}
          </Badge>
        }
        subtitle={<span className="mono">{vm.id}</span>}
        actions={
          <>
            <Button variant="primary" icon={Terminal} disabled={!running} onClick={() => setTab("console")}>
              {t.vmConsole}
            </Button>
            {stopped || reverting ? (
              <Button
                icon={Play}
                disabled={reverting}
                title={reverting ? t.errorVM_REVERTING : undefined}
                loading={action.isPending && action.variables === "start"}
                onClick={() => run("start")}
              >
                {t.vmStart}
              </Button>
            ) : (
              <Button icon={Square} loading={action.isPending && action.variables === "stop"} onClick={() => run("stop")}>
                {t.vmStop}
              </Button>
            )}
            <Button icon={RotateCw} disabled={!running} loading={action.isPending && action.variables === "restart"} onClick={() => run("restart")}>
              {t.vmRestart}
            </Button>
            {snapshotsOn && (
              <Button icon={ImagePlus} disabled={reverting} title={reverting ? t.makeImageReverting : undefined} onClick={() => setMakingImage(true)}>
                {t.makeImage}
              </Button>
            )}
            <Button
              variant="danger"
              icon={Trash2}
              disabled={reverting}
              title={reverting ? t.errorVM_REVERTING : undefined}
              loading={action.isPending && action.variables === "delete"}
              onClick={() => run("delete")}
            >
              {t.vmDelete}
            </Button>
          </>
        }
      />
      {makingImage && <MakeImageDialog projectId={projectId} vm={{ ...vm, status }} onClose={() => setMakingImage(false)} />}
      {action.isError && <Alert tone="error">{errorText(action.error)}</Alert>}
      {vm.revertError && !reverting && (
        <Alert tone="warning" title={t.revertFailedTitle}>
          {vm.revertError}
        </Alert>
      )}
      {(data.failureReason || data.failureMessage) && (
        <Alert tone="error" title={t.detailFailure}>
          {data.failureReason && <strong className="mono">{data.failureReason}</strong>}{" "}
          {data.failureReason === "FailedBackendStorageCreate" ? t.detailNoVMStateStorage : data.failureMessage}
        </Alert>
      )}
      <Tabs
        label={vm.name}
        value={tab}
        onChange={setTab}
        tabs={[
          { value: "overview", label: t.detailTabOverview },
          { value: "network", label: t.detailTabNetwork },
          { value: "volumes", label: t.detailTabVolumes },
          ...(snapshotsOn ? [{ value: "snapshots" as const, label: t.detailTabSnapshots }] : []),
          { value: "console", label: t.detailTabConsole },
          { value: "events", label: `${t.detailTabEvents}${events.length ? ` (${events.length})` : ""}` },
        ]}
      />

      {tab === "overview" && (
        <div className="grid-2">
          <Card title={t.detailEssentials}>
            <DescriptionList
              items={[
                { label: t.status, value: statusText(status) },
                { label: t.detailImage, value: imageLabel },
                {
                  label: t.detailMachineType,
                  value: fill(t.detailMachineTypeValue, { name: machineTypeLabel, cpu: vm.cpu, mem: formatBytes(vm.memoryBytes) }),
                },
                { label: t.created, value: `${formatDateTime(vm.createdAt, language)} (${formatRelative(vm.createdAt, language)})` },
              ]}
            />
          </Card>
          <Card title={t.detailTabNetwork}>
            <DescriptionList
              items={[
                { label: t.detailProject, value: projectName },
                { label: t.vmNetwork, value: networkLabel },
                { label: t.detailIp, value: data.vmiIp },
                ...(data.network
                  ? [
                      { label: t.navFloatingIps, value: data.floatingIp?.address },
                      { label: t.navSecurityGroups, value: (data.securityGroups ?? []).map((group) => group.name).join(", ") || t.sgNone },
                    ]
                  : []),
                { label: t.detailNode, value: data.nodeName },
              ]}
            />
          </Card>
        </div>
      )}

      {tab === "network" && <NetworkTab projectId={projectId} data={data} subnetLabel={subnetLabel} />}

      {tab === "volumes" && (
        <VolumesTab
          projectId={projectId}
          vm={vm}
          rootSize={data.pvcCapacity || formatBytes(vm.rootDiskBytes)}
          imageName={image?.name ?? vm.imageId}
          fromIso={fromIso}
          cdroms={cdroms}
          stopped={stopped}
          rootImport={data.dataVolumePhase && data.dataVolumePhase !== "Succeeded" ? [data.dataVolumePhase, data.dataVolumeStatus].filter(Boolean).join(" · ") : ""}
        />
      )}

      {tab === "snapshots" && snapshotsOn && <SnapshotsTab projectId={projectId} vm={vm} status={status} />}

      {tab === "console" && (
        <div className="stack">
          <div>
            <Segmented<ConsoleView>
              name="console-view"
              label={t.detailTabConsole}
              value={consoleView}
              onChange={setConsoleView}
              options={[
                { value: "screen", label: t.consoleViewScreen },
                { value: "serial", label: t.consoleViewSerial },
              ]}
            />
          </div>
          {consoleView === "screen" ? (
            <ScreenConsole projectId={projectId} vmId={vmId} running={running} />
          ) : (
            <>
              <SerialConsole
                projectId={projectId}
                vmId={vmId}
                running={running}
                onShowBootLog={() => document.getElementById("boot-log")?.scrollIntoView({ behavior: "smooth" })}
              />
              <div id="boot-log">
                <BootLog projectId={projectId} vmId={vmId} running={running} />
              </div>
            </>
          )}
        </div>
      )}

      {tab === "events" && (
        <Card title={t.detailTabEvents} flush>
          {events.length === 0 ? (
            <Empty title={t.detailNoEvents} />
          ) : (
            <ul className="events">
              {events.map((event, index) => {
                const Icon = event.type === "Warning" ? TriangleAlert : event.type === "Error" ? CircleAlert : Info;
                const color = event.type === "Normal" ? "var(--c-text-3)" : "var(--c-warning)";
                return (
                  <li key={`${event.reason}-${index}`}>
                    <Icon size={18} color={color} aria-hidden />
                    <div className="cell-main">
                      <strong>{event.reason}</strong>
                      <span className="event-message">{event.message}</span>
                    </div>
                  </li>
                );
              })}
            </ul>
          )}
        </Card>
      )}
    </>
  );
}

function NetworkTab({ projectId, data, subnetLabel }: { projectId: string; data: VirtualMachineDetail; subnetLabel: string }) {
  const { t, errorText } = useI18n();
  const networking = useVPCNetworking();
  const floatingIpsOn = useFloatingIPsOn();
  const groups = useSecurityGroups(projectId);
  const ips = useFloatingIPs(projectId);
  const { ask, detach } = useDetachFloatingIP(projectId);
  const queryClient = useQueryClient();
  const [dialog, setDialog] = useState<"groups" | "floatingIp">();
  const { network, subnet, floatingIp, virtualMachine: vm } = data;
  if (!network) {
    return (
      <Card title={t.detailTabNetwork}>
        <DescriptionList
          items={[
            { label: t.detailVpc, value: t.vmDefaultNetwork },
            { label: t.detailIp, value: data.vmiIp },
            { label: t.detailEgress, value: t.detailEgressPod },
          ]}
        />
      </Card>
    );
  }
  const attached = data.securityGroups ?? [];
  const vpcGroups = (groups.data ?? []).filter((group) => group.networkId === network.id);
  const ipStatus = ips.data?.find((ip) => ip.id === floatingIp?.id)?.status;
  // Why a floating IP cannot be attached now, if so.
  const blocked = !floatingIpsOn ? t.fipOff : subnet?.type !== "public" ? t.fipNeedsPublic : !data.vmiIp ? t.errorTARGET_ADDRESS_UNKNOWN : undefined;
  return (
    <>
      {detach.isError && <Alert tone="error">{errorText(detach.error)}</Alert>}
      <Card
        title={t.detailTabNetwork}
        actions={
          <>
            <Button disabled={!networking || !groups.isSuccess} title={networking ? undefined : t.networkingOffTitle} onClick={() => setDialog("groups")}>
              {t.sgChange}
            </Button>
            {floatingIp ? (
              <Button loading={detach.isPending} onClick={() => ask(floatingIp, vm.name)}>
                {t.fipDetachTitle}
              </Button>
            ) : (
              <Button disabled={blocked !== undefined} title={blocked} onClick={() => setDialog("floatingIp")}>
                {fill(t.fipAttachTitle, { address: t.nounFloatingIp })}
              </Button>
            )}
          </>
        }
      >
        <DescriptionList
          items={[
            { label: t.detailVpc, value: `${network.name}${network.cidr ? ` (${network.cidr})` : ""}` },
            { label: t.detailSubnet, value: subnetLabel },
            { label: t.detailGateway, value: subnet?.gateway ?? "" },
            { label: t.detailIp, value: data.vmiIp },
            { label: t.detailInternalName, value: data.internalName && <span className="mono">{data.internalName}</span> },
            {
              label: t.navFloatingIps,
              value: floatingIp && (
                <span className="row">
                  <span className="mono">{floatingIp.address}</span>
                  {ipStatus && <FloatingIPStatus status={ipStatus} />}
                </span>
              ),
            },
            {
              label: t.navSecurityGroups,
              value:
                attached.length === 0
                  ? t.sgNone
                  : attached.map((group, index) => (
                      <span key={group.id}>
                        {index > 0 && ", "}
                        <Link to={projectPath(projectId, `security-groups/${group.id}`)}>{group.name}</Link>
                      </span>
                    )),
            },
            { label: t.detailEgress, value: subnet?.type === "public" ? t.detailEgressPublic : t.detailEgressPrivate },
          ]}
        />
      </Card>
      {dialog === "groups" && (
        <SecurityGroupsDialog
          groups={vpcGroups}
          current={attached.map((group) => group.id)}
          save={(ids) => api.setVMSecurityGroups(projectId, vm.id, ids)}
          onSaved={() => {
            void queryClient.invalidateQueries({ queryKey: keys.vm(projectId, vm.id) });
            void queryClient.invalidateQueries({ queryKey: keys.securityGroups(projectId) });
          }}
          onClose={() => setDialog(undefined)}
        />
      )}
      {dialog === "floatingIp" && <AttachToThisDialog projectId={projectId} target={{ type: "vm", id: vm.id }} onClose={() => setDialog(undefined)} />}
    </>
  );
}

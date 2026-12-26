import { useQueryClient } from "@tanstack/react-query";
import { Play, Plus, RefreshCw, RotateCw, Search, Server, Square, Trash2 } from "lucide-react";
import { useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import { api } from "../api";
import { projectPath, useProject } from "../app/Layout";
import { machineTypeMap, machineTypeName, keys, LIST_REFRESH_MS, useAllSubnets, useAllMachineTypes, useImages, useNetworks, useVMs } from "../app/queries";
import { fill, formatBytes, formatDateTime } from "../format";
import { statusTone, useI18n } from "../i18n";
import { ActionMenu, Alert, Badge, Breadcrumbs, Button, Empty, IconButton, Input, ListCard, Select, Spinner, useConfirm, useSelection } from "../ui";
import { BulkDeleteDialog, useDeleteFailureText } from "./listParts";

type PowerAction = "start" | "stop" | "restart";

export function VMList() {
  const { t, language, statusText, errorText } = useI18n();
  const { projectId, projectName } = useProject();
  const navigate = useNavigate();
  const confirm = useConfirm();
  const queryClient = useQueryClient();
  const vms = useVMs(projectId);
  const images = useImages(projectId);
  const networks = useNetworks(projectId);
  const subnets = useAllSubnets(projectId, networks.data);
  const machineTypes = machineTypeMap(useAllMachineTypes().data);
  const [search, setSearch] = useState("");
  const [statusFilter, setStatusFilter] = useState("");
  const [vpcFilter, setVpcFilter] = useState("");
  const [busy, setBusy] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [bulkError, setBulkError] = useState("");
  const failureText = useDeleteFailureText();

  const imageNames = new Map(
    (images.data ?? []).map((image) => [image.id, image.format === "iso" ? fill(t.vmIsoInstall, { name: image.name }) : image.name]),
  );
  const networkNames = new Map((networks.data ?? []).map((network) => [network.id, network.name]));
  const all = vms.data ?? [];
  const statuses = [...new Set(all.map((vm) => vm.status))].sort();
  const query = search.trim().toLowerCase();
  const visible = all.filter((vm) => {
    if (statusFilter && vm.status !== statusFilter) {
      return false;
    }
    const subnet = vm.subnetId ? subnets.byId.get(vm.subnetId) : undefined;
    if (vpcFilter === "-" ? Boolean(vm.subnetId) : vpcFilter && subnet?.networkId !== vpcFilter) {
      return false;
    }
    return (
      !query ||
      [vm.name, vm.id, imageNames.get(vm.imageId) ?? vm.imageId].some((value) => value.toLowerCase().includes(query))
    );
  });
  const selection = useSelection(visible, (vm) => vm.id);
  // Each power action goes only to the picked VMs it applies to.
  const targetsOf: Record<PowerAction, typeof all> = {
    start: selection.picked.filter((vm) => vm.status === "Stopped"),
    stop: selection.picked.filter((vm) => vm.status === "Running"),
    restart: selection.picked.filter((vm) => vm.status === "Running"),
  };

  async function runPower(action: PowerAction) {
    const targets = targetsOf[action];
    if (targets.length === 0) {
      return;
    }
    const names = targets.map((vm) => vm.name).join(", ");
    if (action !== "start") {
      const ok = await confirm({
        title: action === "stop" ? t.vmStopConfirmTitle : t.vmRestartConfirmTitle,
        message: fill(action === "stop" ? t.vmStopConfirm : t.vmRestartConfirm, { names, name: names }),
        confirmLabel: action === "stop" ? t.vmStop : t.vmRestart,
        cancelLabel: t.cancel,
        danger: action === "stop",
      });
      if (!ok) {
        return;
      }
    }
    setBusy(true);
    setBulkError("");
    const call = { start: api.startVM, stop: api.stopVM, restart: api.restartVM }[action];
    const results = await Promise.allSettled(targets.map((vm) => call(projectId, vm.id)));
    const failures = results.filter((result): result is PromiseRejectedResult => result.status === "rejected");
    if (failures.length > 0) {
      setBulkError(fill(t.vmBulkFailed, { n: failures.length, reason: errorText(failures[0].reason) }));
    }
    setBusy(false);
    await queryClient.invalidateQueries({ queryKey: keys.vms(projectId) });
  }

  const countHint = (n: number) => (n > 0 ? fill(t.vmCountHint, { n }) : undefined);

  function networkLabel(subnetId: string | undefined) {
    if (!subnetId) {
      return <span className="muted">{t.vmDefaultNetwork}</span>;
    }
    const subnet = subnets.byId.get(subnetId);
    if (!subnet) {
      return <span className="mono">{subnetId}</span>;
    }
    return (
      <Link to={projectPath(projectId, `vpcs/${subnet.networkId}`)}>
        {networkNames.get(subnet.networkId) ?? subnet.networkId} / {subnet.name}
      </Link>
    );
  }

  return (
    <>
      <Breadcrumbs crumbs={[{ label: projectName, to: projectPath(projectId) }, { label: t.navVMs }]} />
      {bulkError && <Alert tone="error">{bulkError}</Alert>}
      <ListCard
        title={t.vmTitle}
        count={vms.isSuccess ? all.length : undefined}
        description={fill(t.vmSubtitle, { project: projectName })}
        actions={
          <>
            <ActionMenu
              label={t.actions}
              disabled={selection.picked.length === 0}
              loading={busy}
              items={[
                { label: t.vmStart, icon: Play, hint: countHint(targetsOf.start.length), disabled: targetsOf.start.length === 0, onSelect: () => void runPower("start") },
                { label: t.vmStop, icon: Square, hint: countHint(targetsOf.stop.length), disabled: targetsOf.stop.length === 0, onSelect: () => void runPower("stop") },
                {
                  label: t.vmRestart,
                  icon: RotateCw,
                  hint: countHint(targetsOf.restart.length),
                  disabled: targetsOf.restart.length === 0,
                  onSelect: () => void runPower("restart"),
                },
                {
                  label: t.vmDelete,
                  icon: Trash2,
                  hint: countHint(selection.picked.length),
                  danger: true,
                  separatorBefore: true,
                  onSelect: () => {
                    setBulkError("");
                    setDeleting(true);
                  },
                },
              ]}
            />
            <Button variant="primary" icon={Plus} onClick={() => navigate(projectPath(projectId, "vms/new"))}>
              {t.vmCreate}
            </Button>
          </>
        }
        filters={
          <>
            <div className="toolbar-search row" style={{ flexWrap: "nowrap" }}>
              <Search size={16} className="muted" aria-hidden />
              <Input
                type="search"
                aria-label={t.vmSearch}
                placeholder={t.vmSearch}
                value={search}
                onChange={(event) => setSearch(event.target.value)}
              />
            </div>
            <Select
              className="input select toolbar-filter"
              aria-label={t.vmFilterStatus}
              value={statusFilter}
              onChange={(event) => setStatusFilter(event.target.value)}
            >
              <option value="">
                {t.vmFilterStatus}: {t.all}
              </option>
              {statuses.map((status) => (
                <option key={status} value={status}>
                  {statusText(status)}
                </option>
              ))}
            </Select>
            <Select
              className="input select toolbar-filter"
              aria-label={t.vmFilterVpc}
              value={vpcFilter}
              onChange={(event) => setVpcFilter(event.target.value)}
            >
              <option value="">
                {t.vmFilterVpc}: {t.all}
              </option>
              <option value="-">{t.vmDefaultNetwork}</option>
              {(networks.data ?? []).map((network) => (
                <option key={network.id} value={network.id}>
                  {network.name}
                </option>
              ))}
            </Select>
            <IconButton label={t.refresh} icon={RefreshCw} onClick={() => vms.refetch()} />
          </>
        }
        selected={selection.picked.length > 0 ? fill(t.selectedCount, { n: selection.picked.length }) : undefined}
        footer={all.length > 0 ? fill(t.autoRefresh, { s: LIST_REFRESH_MS / 1000 }) : undefined}
      >
        {vms.isLoading ? (
          <Empty title={<Spinner label={t.loading} />} />
        ) : vms.isError ? (
          <div style={{ padding: 16 }}>
            <Alert tone="error">{errorText(vms.error)}</Alert>
          </div>
        ) : all.length === 0 ? (
          <Empty icon={Server} title={t.vmEmpty}>
            {t.vmEmptyHint}
          </Empty>
        ) : visible.length === 0 ? (
          <Empty title={t.vmNoMatch} />
        ) : (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th className="col-check">
                    <input
                      type="checkbox"
                      aria-label={t.vmSelectAll}
                      checked={selection.allPicked}
                      onChange={selection.toggleAll}
                    />
                  </th>
                  <th>{t.name}</th>
                  <th>{t.status}</th>
                  <th>{t.vmImage}</th>
                  <th>{t.vmMachineType}</th>
                  <th>{t.vmNetwork}</th>
                  <th>{t.created}</th>
                </tr>
              </thead>
              <tbody>
                {visible.map((vm) => {
                  return (
                    <tr key={vm.id} className={selection.isPicked(vm) ? "is-selected" : undefined}>
                      <td className="col-check">
                        <input
                          type="checkbox"
                          aria-label={fill(t.vmSelect, { name: vm.name })}
                          checked={selection.isPicked(vm)}
                          onChange={() => selection.toggle(vm)}
                        />
                      </td>
                      <td>
                        <div className="cell-main">
                          <Link to={projectPath(projectId, `vms/${vm.id}`)}>{vm.name}</Link>
                          <span className="cell-sub mono">{vm.id}</span>
                        </div>
                      </td>
                      <td>
                        <Badge tone={statusTone(vm.status)} dot>
                          {statusText(vm.status)}
                        </Badge>
                      </td>
                      <td>{imageNames.get(vm.imageId) ?? vm.imageId}</td>
                      <td>
                        <div className="cell-main">
                          <span>{machineTypeName(vm, machineTypes, t.vmCustomSize)}</span>
                          <span className="cell-sub">
                            {vm.cpu} vCPU · {formatBytes(vm.memoryBytes)} · {formatBytes(vm.rootDiskBytes)}
                          </span>
                        </div>
                      </td>
                      <td>{networkLabel(vm.subnetId)}</td>
                      <td className="muted">{formatDateTime(vm.createdAt, language)}</td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </ListCard>

      {deleting && (
        <BulkDeleteDialog
          noun={t.nounVm}
          message={t.vmDeleteMessage}
          picks={selection.picked.map((vm) => ({ id: vm.id, name: vm.name, detail: statusText(vm.status) }))}
          remove={(pick) => api.deleteVM(projectId, pick.id)}
          onClose={() => setDeleting(false)}
          onDone={(failures) => {
            setDeleting(false);
            setBulkError(failureText(failures));
            selection.clear();
            void queryClient.invalidateQueries({ queryKey: keys.vms(projectId) });
          }}
        />
      )}
    </>
  );
}

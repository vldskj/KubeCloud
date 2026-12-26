import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Plus, Rocket, X } from "lucide-react";
import type { FormEvent, ReactNode } from "react";
import { useEffect, useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import { api } from "../api";
import type { Image, MachineSize, MachineType } from "../api";
import { projectPath, useProject } from "../app/Layout";
import { isHostOf, parseCidr } from "../cidr";
import { keys, useAllSubnets, useCustomMachineType, useImages, useMachineTypes, useNetworks, useVPCNetworking, useSecurityGroups } from "../app/queries";
import { bytesToGib, fill, formatBytes, gibToBytes } from "../format";
import { statusTone, useI18n } from "../i18n";
import { Alert, Badge, Button, Card, DescriptionList, Field, IconButton, Input, PageHeader, Select, Tabs, Textarea } from "../ui";
import { MAX_VOLUMES_PER_VM, volumeNameError, volumeSizeError } from "./volumeParts";
import { SecurityGroupPicker } from "./securityGroupParts";

const unusable = (status: string) => ["Failed", "Missing", "Unavailable"].includes(status);

export function VMCreate() {
  const { t, statusText, errorText } = useI18n();
  const { projectId, projectName } = useProject();
  const networking = useVPCNetworking();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const images = useImages(projectId);
  const machineTypes = useMachineTypes();
  const customSettings = useCustomMachineType().data;
  const networks = useNetworks(projectId);
  const subnets = useAllSubnets(projectId, networks.data);
  const securityGroups = useSecurityGroups(projectId);

  const [name, setName] = useState("");
  const [imageId, setImageId] = useState("");
  // "iso" installs from an ISO onto a blank root disk instead of copying a disk image.
  const [bootMode, setBootMode] = useState<"image" | "iso">("image");
  const [isoId, setIsoId] = useState("");
  const [osType, setOsType] = useState<"linux" | "windows">("linux");
  const [driverIsoId, setDriverIsoId] = useState("");
  const [machineTypeId, setMachineTypeId] = useState("");
  // "custom" enters the size instead of picking a machine type, when an admin allows it.
  const [sizeMode, setSizeMode] = useState<"list" | "custom">("list");
  const [customCpu, setCustomCpu] = useState("2");
  const [customMemory, setCustomMemory] = useState("2");
  const [customDisk, setCustomDisk] = useState("");
  const [customDiskEdited, setCustomDiskEdited] = useState(false);
  const [networkId, setNetworkId] = useState("");
  const [subnetId, setSubnetId] = useState("");
  const [privateIp, setPrivateIp] = useState("");
  // Undefined until the user changes the groups: the VPC's default group.
  const [groupIds, setGroupIds] = useState<string[]>();
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [sshKey, setSshKey] = useState("");
  const [newVolumes, setNewVolumes] = useState<Array<{ key: number; name: string; size: string }>>([]);

  // An install ISO is not a disk; ISO installs come with their own choice.
  const allImages = (images.data ?? []).filter((item) => item.format !== "iso");
  const image = allImages.find((item) => item.id === imageId && item.status === "Ready");
  // An ISO goes in a CD-ROM as a copy of its cache, so it needs that cache ready.
  const isoReady = (item: Image) => item.status === "Ready" && item.cacheStatus === "Ready";
  const allIsos = (images.data ?? []).filter((item) => item.format === "iso");
  const fromIso = bootMode === "iso";
  const iso = allIsos.find((item) => item.id === isoId && isoReady(item));
  const driverIso = osType === "windows" ? allIsos.find((item) => item.id === driverIsoId && item.id !== iso?.id && isoReady(item)) : undefined;
  // The smallest root disk that holds the image: a disk cloned from the image cache is at least the cache, a
  // whole number of GiB (as the API checks). An ISO install starts from a blank disk.
  const imageDisk = fromIso ? 0 : image?.minRootDiskBytes ?? 0;
  const minDisk = !fromIso && image?.cacheStatus === "Ready" ? Math.ceil(imageDisk / GIB) * GIB : imageDisk;
  const fits = (machineType: MachineType) => machineType.rootDiskBytes >= minDisk;
  const machineTypeList = machineTypes.data ?? [];
  const machineType = machineTypeList.find((item) => item.id === machineTypeId);
  const customAllowed = customSettings?.enabled === true;
  const useCustom = customAllowed && sizeMode === "custom";
  const customErrors = customSettings ? checkCustomSize(customCpu, customMemory, customDisk, minDisk, customSettings, t) : {};
  const customSize: MachineSize = { cpu: Number(customCpu), memoryBytes: gibToBytes(customMemory), rootDiskBytes: gibToBytes(customDisk) };
  // The size the VM gets: the picked machine type, or the entered size when it is valid.
  const size: MachineSize | undefined = useCustom
    ? Object.keys(customErrors).length === 0 && customDisk !== ""
      ? customSize
      : undefined
    : machineType && fits(machineType)
      ? machineType
      : undefined;
  // A VPC picked before the API said the cluster has no VPC networking no longer counts.
  const network = networking ? networks.data?.find((item) => item.id === networkId) : undefined;
  const vpcSubnets = network ? subnets.byNetwork.get(network.id) ?? [] : [];
  const subnet = vpcSubnets.find((item) => item.id === subnetId && !unusable(item.status));

  const vpcGroups = network ? (securityGroups.data ?? []).filter((group) => group.networkId === network.id) : [];
  const pickedGroups = vpcGroups.filter((group) => (groupIds ? groupIds.includes(group.id) : group.isDefault));

  // Pick the first ready image, then keep the machine type one whose disk holds the image.
  useEffect(() => {
    if (!image) {
      const firstReady = allImages.find((item) => item.status === "Ready");
      if (firstReady && firstReady.id !== imageId) {
        setImageId(firstReady.id);
      }
    }
  }, [allImages, image, imageId]);
  useEffect(() => {
    if (!iso) {
      const firstReady = allIsos.find(isoReady);
      if (firstReady && firstReady.id !== isoId) {
        setIsoId(firstReady.id);
      }
    }
    // isoReady is the same function each render in effect.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [allIsos, iso, isoId]);
  useEffect(() => {
    if (machineTypeList.length > 0 && (!machineType || !fits(machineType))) {
      const next = machineTypeList.find(fits);
      if (next && next.id !== machineTypeId) {
        setMachineTypeId(next.id);
      }
    }
    // fits only depends on minDisk.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [machineTypeList, machineType, machineTypeId, minDisk]);
  // Until the user types a disk size, suggest the smallest whole GiB that holds the image: 10 GiB, or the
  // admin's limit when that is lower.
  const maxDisk = customSettings?.maxRootDiskBytes;
  useEffect(() => {
    if (!customDiskEdited) {
      const suggested = Math.max(Math.ceil(minDisk / GIB) * GIB, Math.min(10 * GIB, maxDisk ?? 10 * GIB));
      setCustomDisk(bytesToGib(suggested));
    }
  }, [minDisk, maxDisk, customDiskEdited]);

  const create = useMutation({
    mutationFn: () =>
      api.createVM(projectId, {
        name: name.trim(),
        ...(fromIso && iso ? { boot: { iso: iso.id, driverIso: driverIso?.id, osType } } : { imageId }),
        ...(useCustom ? { custom: customSize } : { machineTypeId }),
        subnetId: subnet?.id,
        privateIp: subnet ? privateIp.trim() || undefined : undefined,
        securityGroupIds: subnet && groupIds ? pickedGroups.map((group) => group.id) : undefined,
        cloudInit: fromIso
          ? undefined
          : {
              username: username.trim() || undefined,
              password: password || undefined,
              sshPublicKey: sshKey.trim() || undefined,
            },
        volumes: newVolumes.length ? newVolumes.map((v) => ({ name: v.name.trim(), sizeGiB: Number(v.size) })) : undefined,
      }),
    onSuccess: (vm) => {
      void queryClient.invalidateQueries({ queryKey: keys.vms(projectId) });
      void queryClient.invalidateQueries({ queryKey: keys.securityGroups(projectId) });
      navigate(projectPath(projectId, `vms/${vm.id}`));
    },
  });

  const subnetMissing = network !== undefined && !subnet;
  const privateIpInvalid =
    subnet !== undefined && privateIp.trim() !== "" && (privateIp.trim() === subnet.gateway || !isHostOf(privateIp.trim(), parseCidr(subnet.cidr)));
  const groupsMissing = network !== undefined && groupIds !== undefined && pickedGroups.length === 0;
  const volumeNames = newVolumes.map((v) => v.name.trim());
  const volumesValid = newVolumes.every(
    (v, i) => v.name.trim() !== "" && !volumeNameError(t, v.name) && !volumeSizeError(t, v.size) && volumeNames.indexOf(v.name.trim()) === i,
  );
  const volumeGiB = newVolumes.reduce((sum, v) => sum + (Number(v.size) || 0), 0);
  const canCreate = name.trim() !== "" && Boolean(fromIso ? iso : image) && Boolean(size) && !subnetMissing && !privateIpInvalid && !groupsMissing && volumesValid;
  const setVolume = (key: number, change: Partial<{ name: string; size: string }>) =>
    setNewVolumes(newVolumes.map((v) => (v.key === key ? { ...v, ...change } : v)));

  function submit(event: FormEvent) {
    event.preventDefault();
    if (canCreate && !create.isPending) {
      create.mutate();
    }
  }

  const choices = fromIso ? allIsos : allImages;
  const groups: Array<{ label: string; items: Image[] }> = [
    { label: t.createPublicImages, items: choices.filter((item) => item.scope === "public") },
    { label: `${t.createProjectImages} · ${projectName}`, items: choices.filter((item) => item.scope === "project") },
  ];
  const pickedId = fromIso ? isoId : imageId;
  const usable = (item: Image) => (fromIso ? isoReady(item) : item.status === "Ready");

  return (
    <form onSubmit={submit} className="stack">
      <PageHeader
        crumbs={[
          { label: projectName, to: projectPath(projectId) },
          { label: t.navVMs, to: projectPath(projectId, "vms") },
          { label: t.createTitle },
        ]}
        title={t.createTitle}
        subtitle={t.createSubtitle}
      />
      <div className="create-layout">
        <div className="stack">
          <Card title={<Step n={1}>{t.createStepName}</Step>}>
            <Field label={t.createNameLabel} hint={t.createNameHint}>
              {(id) => (
                <Input id={id} value={name} onChange={(event) => setName(event.target.value)} placeholder="web-01" required autoFocus />
              )}
            </Field>
          </Card>

          <Card
            title={<Step n={2}>{t.createStepImage}</Step>}
            actions={<Link to={projectPath(projectId, "images")}>{t.createRegisterImage}</Link>}
          >
            <Tabs
              label={t.createStepImage}
              tabs={[
                { value: "image", label: t.createBootImage },
                { value: "iso", label: t.createBootIso },
              ]}
              value={bootMode}
              onChange={setBootMode}
            />
            {!images.isLoading && !choices.some(usable) && <Alert tone="warning">{fromIso ? t.createNoIsos : t.createNoImages}</Alert>}
            {groups.map(
              (group) =>
                group.items.length > 0 && (
                  <div key={group.label} role="radiogroup" aria-label={group.label}>
                    <div className="choice-group-label">{group.label}</div>
                    <div className="choice-grid">
                      {group.items.map((item) => (
                        <label className="choice" key={item.id}>
                          <input
                            type="radio"
                            name={fromIso ? "iso" : "image"}
                            value={item.id}
                            checked={item.id === pickedId}
                            disabled={!usable(item)}
                            onChange={() => (fromIso ? setIsoId(item.id) : setImageId(item.id))}
                          />
                          <span className="row spread">
                            <span className="choice-title">{item.name}</span>
                            {!usable(item) && (
                              <Badge tone={statusTone(item.status)} dot>
                                {statusText(item.status)}
                              </Badge>
                            )}
                          </span>
                          <span className="choice-sub">
                            {fromIso
                              ? `${t.imgFormatIso}${item.virtualSizeBytes ? ` · ${formatBytes(item.virtualSizeBytes)}` : ""}`
                              : `${item.osType} · ${
                                  item.minRootDiskBytes ? fill(t.createMinMachineType, { size: formatBytes(item.minRootDiskBytes) }) : t.createSizeUnknown
                                }`}
                          </span>
                        </label>
                      ))}
                    </div>
                  </div>
                ),
            )}
            {choices.some((item) => item.status === "Importing") && <p className="muted small">{t.createImageImporting}</p>}
            {fromIso && (
              <div className="form-grid">
                <Field label={t.createOs}>
                  {(id) => (
                    <Select id={id} value={osType} onChange={(event) => setOsType(event.target.value as "linux" | "windows")}>
                      <option value="linux">Linux</option>
                      <option value="windows">Windows</option>
                    </Select>
                  )}
                </Field>
                {osType === "windows" && (
                  <Field label={t.createDriverIso} error={driverIso ? undefined : t.createNoDriver}>
                    {(id) => (
                      <Select id={id} value={driverIso?.id ?? ""} onChange={(event) => setDriverIsoId(event.target.value)}>
                        <option value="">{t.none}</option>
                        {allIsos
                          .filter((item) => item.id !== iso?.id && isoReady(item))
                          .map((item) => (
                            <option key={item.id} value={item.id}>
                              {item.name}
                            </option>
                          ))}
                      </Select>
                    )}
                  </Field>
                )}
              </div>
            )}
            {fromIso && osType === "windows" && <Alert tone="warning">{t.createWindowsKeyPrompt}</Alert>}
          </Card>

          <Card title={<Step n={3}>{t.createStepMachineType}</Step>} flush>
            {customAllowed && (
              <div className="card-tabs">
                <Tabs
                  label={t.createStepMachineType}
                  tabs={[
                    { value: "list", label: t.createSizeList },
                    { value: "custom", label: t.vmCustomSize },
                  ]}
                  value={sizeMode}
                  onChange={setSizeMode}
                />
              </div>
            )}
            {useCustom && customSettings ? (
              <div className="stack" style={{ padding: 16 }}>
                <div className="form-grid">
                  <Field label={t.adminMachineTypeCpu} hint={fill(t.createCustomRange, { min: "1", max: String(customSettings.maxCpu) })} error={customErrors.cpu}>
                    {(id) => <Input id={id} type="number" min={1} max={customSettings.maxCpu} step={1} value={customCpu} onChange={(event) => setCustomCpu(event.target.value)} />}
                  </Field>
                  <Field
                    label={t.adminMachineTypeMemory}
                    hint={fill(t.createCustomRange, { min: "0.125", max: bytesToGib(customSettings.maxMemoryBytes) })}
                    error={customErrors.memory}
                  >
                    {(id) => <Input id={id} type="number" min={0.125} step={0.125} value={customMemory} onChange={(event) => setCustomMemory(event.target.value)} />}
                  </Field>
                  <Field
                    label={t.adminMachineTypeDisk}
                    hint={fill(t.createCustomRange, { min: String(Math.ceil((Math.max(minDisk, GIB) / GIB) * 100) / 100), max: bytesToGib(customSettings.maxRootDiskBytes) })}
                    error={customErrors.disk}
                  >
                    {(id) => <Input id={id} type="number" min={1} step={1} value={customDisk} onChange={(event) => {
                          setCustomDisk(event.target.value);
                          setCustomDiskEdited(true);
                        }} />}
                  </Field>
                </div>
                <p className="muted small">{t.createCustomNote}</p>
              </div>
            ) : (
            <div className="table-wrap" role="radiogroup" aria-label={t.createStepMachineType}>
              <table className="table machine-type-table">
                <thead>
                  <tr>
                    <th>{t.vmMachineType}</th>
                    <th>{t.vcpu}</th>
                    <th>{t.memory}</th>
                    <th>{t.createRootDisk}</th>
                    <th>{t.vmImage}</th>
                  </tr>
                </thead>
                <tbody>
                  {machineTypeList.map((item) => {
                    const ok = fits(item);
                    return (
                      <tr key={item.id} className={item.id === machineTypeId ? "is-selected" : ok ? "" : "is-disabled"}>
                        <td>
                          <label>
                            <input
                              type="radio"
                              name="machine-type"
                              value={item.id}
                              checked={item.id === machineTypeId}
                              disabled={!ok}
                              onChange={() => setMachineTypeId(item.id)}
                            />
                            <strong>{item.name}</strong>
                          </label>
                        </td>
                        <td>{item.cpu}</td>
                        <td>{formatBytes(item.memoryBytes)}</td>
                        <td>{formatBytes(item.rootDiskBytes)}</td>
                        <td>
                          <Badge tone={ok ? "success" : "neutral"}>{ok ? t.createFits : t.createTooSmall}</Badge>
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
            )}
          </Card>

          <Card title={<Step n={4}>{t.createStepNetwork}</Step>}>
            <div className="stack">
              {!networking ? (
                <Alert tone="info">{t.networkingOffVm}</Alert>
              ) : (
                <>
                  <Field label={t.detailVpc}>
                    {(id) => (
                      <Select
                        id={id}
                        value={networkId}
                        onChange={(event) => {
                          setNetworkId(event.target.value);
                          setSubnetId("");
                          setGroupIds(undefined);
                        }}
                      >
                        <option value="">{t.createNoVpc}</option>
                        {(networks.data ?? []).map((item) => (
                          <option key={item.id} value={item.id}>
                            {item.name}
                            {item.cidr ? ` (${item.cidr})` : ""}
                          </option>
                        ))}
                      </Select>
                    )}
                  </Field>
                  {networkId !== "" && (
                    <div role="radiogroup" aria-label={t.createSubnetLabel}>
                      <div className="choice-group-label">{t.createSubnetLabel}</div>
                      {vpcSubnets.length === 0 ? (
                        <Alert tone="warning">{t.createNoSubnets}</Alert>
                      ) : (
                        <div className="choice-grid">
                          {vpcSubnets.map((item) => (
                            <label className="choice" key={item.id}>
                              <input
                                type="radio"
                                name="subnet"
                                value={item.id}
                                checked={item.id === subnetId}
                                // A subnet the cluster failed to set up, or no longer has, cannot take a VM.
                                disabled={unusable(item.status)}
                                onChange={() => setSubnetId(item.id)}
                              />
                              <span className="row spread">
                                <span className="choice-title">{item.name}</span>
                                <Badge tone={item.type === "public" ? "info" : "neutral"}>
                                  {item.type === "public" ? t.subnetPublic : t.subnetPrivate}
                                </Badge>
                              </span>
                              <span className="choice-sub">
                                {item.cidr} · {unusable(item.status) ? statusText(item.status) : item.type === "public" ? t.subnetPublicHint : t.subnetPrivateHint}
                              </span>
                            </label>
                          ))}
                        </div>
                      )}
                    </div>
                  )}
                  {subnet && (
                    <Field label={t.detailIp} error={privateIpInvalid ? fill(t.createPrivateIpInvalid, { cidr: subnet.cidr }) : undefined}>
                      {(id) => (
                        <Input id={id} className="input mono" value={privateIp} placeholder={t.createPrivateIpAuto} onChange={(event) => setPrivateIp(event.target.value)} />
                      )}
                    </Field>
                  )}
                  {vpcGroups.length > 0 && (
                    <div>
                      <div className="choice-group-label">{t.navSecurityGroups}</div>
                      <SecurityGroupPicker groups={vpcGroups} picked={pickedGroups.map((group) => group.id)} onChange={setGroupIds} />
                    </div>
                  )}
                  {networkId === "" && <Alert tone="info">{t.createPodNetworkNote}</Alert>}
                </>
              )}
            </div>
          </Card>

          <Card
            title={<Step n={5}>{t.createStepVolumes}</Step>}
            description={t.createVolumesHint}
            actions={
              <Button
                size="sm"
                icon={Plus}
                disabled={newVolumes.length >= MAX_VOLUMES_PER_VM}
                onClick={() =>
                  setNewVolumes([
                    ...newVolumes,
                    { key: Date.now(), name: `${name.trim() || "vm"}-data${newVolumes.length ? `-${newVolumes.length + 1}` : ""}`, size: "20" },
                  ])
                }
              >
                {t.createVolumeAdd}
              </Button>
            }
          >
            {newVolumes.length === 0 ? (
              <p className="muted" style={{ margin: 0 }}>
                {t.createVolumesNone}
              </p>
            ) : (
              <div className="stack">
                {newVolumes.map((v, i) => (
                  <div key={v.key} className="volume-row">
                    <Field
                      label={t.name}
                      error={volumeNameError(t, v.name) ?? (volumeNames.indexOf(v.name.trim()) !== i ? t.errorVOLUME_NAME_TAKEN : undefined)}
                    >
                      {(id) => <Input id={id} value={v.name} onChange={(event) => setVolume(v.key, { name: event.target.value })} autoComplete="off" />}
                    </Field>
                    <Field label={t.volSizeGiB} error={volumeSizeError(t, v.size)}>
                      {(id) => (
                        <Input id={id} type="number" min={1} max={1024} value={v.size} onChange={(event) => setVolume(v.key, { size: event.target.value })} />
                      )}
                    </Field>
                    <IconButton
                      icon={X}
                      label={fill(t.createVolumeRemove, { name: v.name || t.nounVolume })}
                      onClick={() => setNewVolumes(newVolumes.filter((x) => x.key !== v.key))}
                    />
                  </div>
                ))}
              </div>
            )}
          </Card>

          {!fromIso && (
          <Card title={<Step n={6}>{t.createStepAccess}</Step>}>
            <div className="form-grid">
              <Field label={t.createUsername} hint={t.createUsernameHint}>
                {(id) => <Input id={id} value={username} onChange={(event) => setUsername(event.target.value)} autoComplete="off" />}
              </Field>
              <Field label={t.createPassword}>
                {(id) => (
                  <Input
                    id={id}
                    type="password"
                    value={password}
                    onChange={(event) => setPassword(event.target.value)}
                    autoComplete="new-password"
                  />
                )}
              </Field>
            </div>
            <div style={{ marginTop: 14 }}>
              <Field label={t.createSshKey}>
                {(id) => (
                  <Textarea
                    id={id}
                    value={sshKey}
                    onChange={(event) => setSshKey(event.target.value)}
                    placeholder="ssh-ed25519 AAAA..."
                    rows={2}
                  />
                )}
              </Field>
            </div>
          </Card>
          )}
        </div>

        <div className="create-summary">
          <Card title={t.createSummary}>
            <div className="stack">
              <DescriptionList
                items={[
                  { label: t.name, value: name.trim() || t.createNotChosen },
                  fromIso
                    ? { label: t.createInstallIso, value: iso ? iso.name + (driverIso ? ` + ${driverIso.name}` : "") : t.createNotChosen }
                    : { label: t.vmImage, value: image?.name ?? t.createNotChosen },
                  {
                    label: t.vmMachineType,
                    value: size
                      ? `${useCustom ? t.vmCustomSize : machineType?.name} · ${size.cpu} vCPU · ${formatBytes(size.memoryBytes)}`
                      : t.createNotChosen,
                  },
                  { label: t.createRootDisk, value: size ? formatBytes(size.rootDiskBytes) : "" },
                  {
                    label: t.vmNetwork,
                    value: network ? `${network.name} / ${subnet?.name ?? "?"}` : t.vmDefaultNetwork,
                  },
                  ...(network
                    ? [{ label: t.navSecurityGroups, value: pickedGroups.map((group) => group.name).join(", ") || t.createNotChosen }]
                    : []),
                  {
                    label: t.navVolumes,
                    value: newVolumes.length
                      ? fill(t.createVolumesSummary, { n: newVolumes.length, size: formatBytes(volumeGiB * 1024 ** 3) })
                      : t.none,
                  },
                ]}
              />
              {size && (
                <div className="cell-main">
                  <span className="row">
                    <span className="small">{t.createUsage}</span>
                    <Badge>{t.dashQuotaUnset}</Badge>
                  </span>
                  <span className="cell-sub">
                    {fill(t.createUsageValue, {
                      cpu: size.cpu,
                      mem: formatBytes(size.memoryBytes),
                      disk: formatBytes(size.rootDiskBytes),
                    })}
                  </span>
                </div>
              )}
              {subnetMissing && vpcSubnets.length > 0 && <Alert tone="warning">{t.createSubnetRequired}</Alert>}
              {create.isError && <Alert tone="error">{errorText(create.error)}</Alert>}
              <Button type="submit" variant="primary" icon={Rocket} disabled={!canCreate} loading={create.isPending}>
                {create.isPending ? t.creating : t.createSubmit}
              </Button>
              <Button variant="ghost" onClick={() => navigate(projectPath(projectId, "vms"))}>
                {t.cancel}
              </Button>
            </div>
          </Card>
        </div>
      </div>
    </form>
  );
}

function Step({ n, children }: { n: number; children: ReactNode }) {
  return (
    <span className="step-title">
      <span className="step-number">{n}</span>
      {children}
    </span>
  );
}

const GIB = 1024 ** 3;

// checkCustomSize returns an error message per field of an entered VM size, or none when it can be created:
// the same limits the API applies (at least 1 vCPU, 128 MiB and 1 GiB, at most the admin's limits) plus a
// disk that holds the image.
function checkCustomSize(
  cpu: string,
  memory: string,
  disk: string,
  minDisk: number,
  settings: { maxCpu: number; maxMemoryBytes: number; maxRootDiskBytes: number },
  t: { createCustomOutOfRange: string; createCustomDiskSmall: string },
) {
  const errors: { cpu?: string; memory?: string; disk?: string } = {};
  const cpuValue = Number(cpu);
  if (!Number.isInteger(cpuValue) || cpuValue < 1 || cpuValue > settings.maxCpu) {
    errors.cpu = t.createCustomOutOfRange;
  }
  const memoryBytes = gibToBytes(memory);
  if (!(memoryBytes >= 128 * 1024 ** 2) || memoryBytes > settings.maxMemoryBytes) {
    errors.memory = t.createCustomOutOfRange;
  }
  const diskBytes = gibToBytes(disk);
  if (!(diskBytes >= GIB) || diskBytes > settings.maxRootDiskBytes) {
    errors.disk = t.createCustomOutOfRange;
  } else if (diskBytes < minDisk) {
    errors.disk = t.createCustomDiskSmall;
  }
  return errors;
}

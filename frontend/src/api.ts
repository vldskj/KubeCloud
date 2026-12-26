export type HealthResponse = {
  service: string;
  status: string;
  version: string;
  // False when the cluster has no VPC networking: VMs then only use the default pod network. Absent from
  // older APIs, which means true.
  vpcNetworking?: boolean;
  // False when public subnets cannot get out (no external network for NAT): only private subnets then.
  publicSubnets?: boolean;
  // True when an address range for floating IPs is set and the external network exists.
  floatingIps?: boolean;
  // True when the cluster serves volume snapshots. Absent from older APIs, which means false.
  snapshots?: boolean;
  // True when the cluster can run containers. Absent from older APIs, which means false.
  containers?: boolean;
};

export type Role = "admin" | "user";

export type Me = { id: string; displayName: string; role: Role; mustChangePassword: boolean };

export type User = {
  id: string;
  displayName: string;
  role: Role;
  disabled: boolean;
  mustChangePassword: boolean;
  createdAt: string;
  lastLoginAt: string | null;
  projects: { id: string; name: string }[]; // where they are a member; admins use every project
};

export type ProjectSummary = Project & { createdAt: string; memberCount: number; vmCount: number; containerCount: number };

export type ProjectMember = { id: string; displayName: string; disabled: boolean; addedAt: string };

export type Project = {
  id: string;
  name: string;
  description: string;
  createdAt: string;
};

export type MachineType = {
  id: string;
  name: string;
  cpu: number;
  memoryBytes: number;
  rootDiskBytes: number;
  enabled: boolean;
  vmCount?: number; // admin listing only
};

export type MachineTypeInput = {
  name: string;
  cpu: number;
  memoryBytes: number;
  rootDiskBytes: number;
};

export type Network = {
  id: string;
  projectId: string;
  name: string;
  cidr: string; // empty for VPCs created before VPC CIDRs existed
  // Ready, Provisioning, Failed, Missing (not in the cluster) or Unavailable (no VPC networking), read from the cluster.
  status: string;
  statusMessage?: string;
  createdAt: string;
};

export type Subnet = {
  id: string;
  networkId: string;
  projectId: string;
  name: string;
  cidr: string;
  gateway: string;
  type: "private" | "public";
  status: string;
  statusMessage?: string;
  createdAt: string;
};

export type SubnetInput = { name: string; cidr: string; type: "private" | "public" };

export type Image = {
  id: string;
  projectId: string;
  name: string;
  osType: string;
  sourceUrl: string;
  status: string; // Uploading | Importing | Ready | Failed
  createdAt: string;
  scope: "public" | "project"; // public images come from an admin and every project can use them
  virtualSizeBytes?: number; // missing when the size could not be read (non-qcow2 image)
  minRootDiskBytes?: number; // smallest machine type root disk that holds the image
  vmCount?: number; // admin listing only
  cacheStatus?: string;
  statusMessage?: string; // why the import failed
  sourceKind: "url" | "upload" | "snapshot";
  sourceSnapshotId?: string;
  sourceName?: string; // "<snapshot> (<vm>)" for an image made from a snapshot; kept after the snapshot goes
  format: "disk" | "iso";
  firmware: "bios" | "efi";
  progress?: number; // percent filled while importing, when known
};

export type VirtualMachine = {
  id: string;
  projectId: string;
  name: string;
  imageId: string;
  machineTypeId?: string; // absent when the size was entered instead of picked
  status: string;
  createdAt: string;
  subnetId?: string;
  // The VM's own size, saved at creation.
  cpu: number;
  memoryBytes: number;
  rootDiskBytes: number;
  privateIp?: string; // in the VM list only, while the VM runs
  revertingTo?: string; // the snapshot its root disk is being reverted to
  revertError?: string; // why the last revert of its root disk failed
  osType: string; // linux or windows
  firmware: string; // bios or efi
  // A VM installed from an ISO: imageId is the install ISO, still in CD-ROM 0 while installIsoAttached, and
  // driverIsoImageId the driver ISO in CD-ROM 1.
  installIsoAttached: boolean;
  driverIsoImageId?: string;
};

export type MachineSize = {
  cpu: number;
  memoryBytes: number;
  rootDiskBytes: number;
};

// Whether users may enter a VM size instead of picking a machine type, and the largest size allowed.
export type CustomMachineTypeSettings = {
  enabled: boolean;
  maxCpu: number;
  maxMemoryBytes: number;
  maxRootDiskBytes: number;
};

export type RuntimeEvent = {
  type: string;
  reason: string;
  message: string;
};

export type VirtualMachineDetail = {
  virtualMachine: VirtualMachine;
  runtimeStatus: string;
  failureReason: string;
  failureMessage: string;
  vmiPhase: string;
  vmiIp: string;
  nodeName: string;
  dataVolumePhase: string;
  dataVolumeStatus: string;
  pvcPhase: string;
  pvcCapacity: string;
  consoleAvailable: boolean;
  subnet?: Subnet;
  network?: Network;
  securityGroups?: SecurityGroupRef[] | null;
  floatingIp?: { id: string; address: string };
  internalName?: string; // the VM's name inside its VPC
  events: RuntimeEvent[] | null; // null when the cluster reported none
};

export type SecurityGroupRef = { id: string; name: string };

export type SecurityGroup = {
  id: string;
  projectId: string;
  networkId: string;
  networkName: string;
  name: string;
  description: string;
  isDefault: boolean; // made and deleted with its VPC
  inboundRuleCount: number;
  outboundRuleCount: number;
  vmCount: number;
  containerCount: number;
  createdAt: string;
};

export type RuleDirection = "inbound" | "outbound";
export type RuleProtocol = "tcp" | "udp" | "icmp" | "all";

export type SecurityGroupRuleInput = {
  direction: RuleDirection;
  protocol: RuleProtocol;
  portMin?: number; // tcp and udp only
  portMax?: number;
  // Exactly one of the two.
  remoteCidr?: string;
  remoteGroupId?: string;
  description: string;
};

export type SecurityGroupRule = {
  id: string;
  direction: RuleDirection;
  protocol: RuleProtocol;
  portMin: number | null;
  portMax: number | null;
  remoteCidr: string | null;
  remoteGroupId: string | null;
  remoteGroupName: string | null;
  description: string;
  createdAt: string;
};

// SecurityGroupVM is a VM or a container that uses a group.
export type SecurityGroupVM = {
  id: string;
  name: string;
  subnetId: string;
  subnetName: string;
  privateIp: string; // empty when a VM is off
  securityGroups: SecurityGroupRef[];
};

export type SecurityGroupDetail = SecurityGroup & { rules: SecurityGroupRule[]; vms: SecurityGroupVM[]; containers: SecurityGroupVM[] };

export type FloatingIP = {
  id: string;
  projectId: string;
  address: string;
  status: string; // Available (not attached) | Provisioning | Ready
  createdAt: string;
  target: { type: string; id: string; name: string; networkId: string; networkName: string; privateIp: string } | null;
};

export type FloatingIPTargetType = "vm" | "load_balancer" | "container";

export type BalancingAlgorithm = "round_robin" | "least_connections" | "source_ip";

export type LoadBalancerTarget = {
  // Either the VM or the container is set; the other two are empty.
  vmId: string;
  vmName: string;
  containerId: string;
  containerName: string;
  privateIp: string; // empty while a VM is off
  status: string; // healthy | unhealthy | unknown
  blockedBySecurityGroup: boolean;
};

export type LoadBalancerListener = {
  port: number;
  targetPort: number;
  algorithm: BalancingAlgorithm;
  allowedCidrs: string[];
  targets: LoadBalancerTarget[];
};

export type LoadBalancerListenerInput = Omit<LoadBalancerListener, "targets"> & { vmIds: string[]; containerIds: string[] };

export type LoadBalancer = {
  id: string;
  projectId: string;
  networkId: string;
  networkName: string;
  subnetId: string;
  subnetName: string;
  name: string;
  privateIp: string;
  status: string; // Provisioning | Ready | Deleting
  listeners: LoadBalancerListener[];
  floatingIp: { id: string; address: string } | null;
  createdAt: string;
};

export type RestartPolicy = "always" | "on_failure" | "never";

export type ContainerInput = {
  name: string;
  image: string;
  cpuMillis: number;
  memoryBytes: number;
  subnetId: string;
  securityGroupIds: string[];
  restartPolicy: RestartPolicy;
  command: string[]; // empty for the image's own
  env: { name: string; value: string }[];
};

export type Container = Omit<ContainerInput, "securityGroupIds"> & {
  id: string;
  projectId: string;
  networkId: string;
  networkName: string;
  subnetName: string;
  subnetType: "private" | "public";
  diskBytes: number;
  privateIp: string;
  securityGroups: SecurityGroupRef[];
  floatingIp: { id: string; address: string } | null;
  createdAt: string;
  status: string; // Creating | Running | Restarting | Exited | Stopping | Stopped | Error | Deleting
  reason: string; // why the status is Error, such as IMAGE_PULL_FAILED
  message: string; // the cluster's own wording
  exitCode: number | null; // of the last run that ended
  restartCount: number;
  startedAt: string | null;
  finishedAt: string | null;
};

export type ConsoleCapability = {
  available: boolean;
  inUse: boolean; // another browser or client holds the serial console
  screenInUse?: boolean; // another browser holds the screen
  message: string;
};

export type PreflightCheck = {
  name: string;
  status: string;
  message: string;
};

export type PreflightResult = {
  status: string;
  checks: PreflightCheck[];
};

export type CreateVirtualMachineRequest = {
  name: string;
  // Exactly one of the two: a disk image, or an ISO install onto a blank root disk (no cloud-init then).
  imageId?: string;
  boot?: { iso: string; driverIso?: string; osType: "linux" | "windows" };
  // Exactly one of the two.
  machineTypeId?: string;
  custom?: MachineSize;
  subnetId?: string;
  privateIp?: string; // any free address when absent
  securityGroupIds?: string[]; // the VPC's default group when absent
  cloudInit?: {
    username?: string;
    password?: string;
    sshPublicKey?: string;
  };
  // New blank volumes, created and attached with the VM.
  volumes?: NewVolume[];
};

export type Volume = {
  id: string;
  projectId: string;
  name: string;
  sizeBytes: number;
  vmId?: string; // the attached VM
  // Creating | Available | Attaching | InUse | Detaching | Reverting | Failed | Missing
  status: string;
  statusMessage?: string;
  devicePath?: string; // where an attached volume shows up inside the guest
  sourceSnapshotId?: string; // the snapshot it was made from
  revertingTo?: string; // the snapshot it is being reverted to
  revertError?: string; // why the last revert failed
  createdAt: string;
};

export type Snapshot = {
  id: string;
  projectId: string;
  name: string;
  source: "volume" | "rootdisk";
  // Of a volume snapshot.
  volumeId: string;
  volumeName: string; // kept after the volume is deleted
  // Of a root disk snapshot; vmId is gone once the VM is deleted.
  vmId?: string;
  vmName?: string;
  sizeBytes: number; // the volume's size, which a volume made from it gets
  storedBytes?: number; // compressed size it takes, once ready
  // Creating | Ready | Failed | Missing
  status: string;
  statusMessage?: string;
  createdAt: string;
};

export type NewVolume = { name: string; sizeGiB: number };

export type CreateImageRequest = {
  name: string;
  osType?: string; // defaults to the source VM's for a snapshot or a VM
  source?: "url" | "upload" | "snapshot" | "vm"; // url when left out
  sourceUrl?: string;
  snapshotId?: string; // a ready root disk snapshot
  vmId?: string; // a stopped VM, snapshotted first
  format?: "disk" | "iso"; // disk when left out
  // An upload's file, sent next with PUT to imageUploadPath: its name, size and first 512 bytes in base64.
  fileName?: string;
  fileBytes?: number;
  header?: string;
};

// imageUploadPath is where an uploaded image's file goes: projectId null for a public image.
export const imageUploadPath = (projectId: string | null, imageId: string) =>
  `${import.meta.env.VITE_API_BASE_URL ?? ""}/api/v1${projectId ? `/projects/${projectId}` : "/admin"}/images/${imageId}/upload`;

// Same origin by default: nginx (deployed) and the Vite dev server (npm run dev) proxy /api to the API.
const apiBaseUrl = import.meta.env.VITE_API_BASE_URL ?? "";

// ApiError carries the backend's error code (e.g. SUBNET_CIDR_OVERLAP) so the UI can explain the failure.
export class ApiError extends Error {
  constructor(
    readonly code: string,
    readonly status: number,
    message: string,
  ) {
    super(message);
  }
}

// send answers with a response that is not an error.
async function send(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<Response> {
  let response: Response;
  try {
    response = await fetch(`${apiBaseUrl}/api/v1${path}`, {
      method,
      headers: body === undefined ? undefined : { "Content-Type": "application/json" },
      body: body === undefined ? undefined : JSON.stringify(body),
      signal,
    });
  } catch (error) {
    throw new ApiError("NETWORK_ERROR", 0, error instanceof Error ? error.message : "network error");
  }
  if (!response.ok) {
    let code = "";
    let message = `${method} ${path}: ${response.status}`;
    try {
      const payload = (await response.json()) as { error?: { code?: string; message?: string } };
      code = payload.error?.code ?? "";
      message = payload.error?.message ?? message;
    } catch {
      // Not a JSON error body (e.g. a proxy error page).
    }
    throw new ApiError(code, response.status, message);
  }
  return response;
}

async function request<T>(method: string, path: string, body?: unknown): Promise<T> {
  const response = await send(method, path, body);
  if (response.status === 204 || response.status === 202) {
    return undefined as T;
  }
  const text = await response.text();
  return (text ? JSON.parse(text) : undefined) as T;
}

async function data<T>(method: string, path: string, body?: unknown): Promise<T> {
  const payload = await request<{ data: T }>(method, path, body);
  return payload.data;
}

const vmPath = (projectId: string, vmId: string) => `/projects/${projectId}/vms/${vmId}`;
const containerPath = (projectId: string, id: string) => `/projects/${projectId}/containers/${id}`;

export const api = {
  health: () => request<HealthResponse>("GET", "/health"),
  // Null when nobody is logged in.
  me: () =>
    data<Me>("GET", "/auth/me").catch((error: unknown) => {
      if (error instanceof ApiError && error.status === 401) {
        return null;
      }
      throw error;
    }),
  login: (login: { id: string; password: string; remember: boolean }) => data<Me>("POST", "/auth/login", login),
  logout: () => request<void>("POST", "/auth/logout"),
  changePassword: (current: string, next: string) => request<void>("PUT", "/auth/password", { current, new: next }),

  preflight: () => data<PreflightResult>("GET", "/preflight"),
  projects: () => data<Project[]>("GET", "/projects"),
  machineTypes: () => data<MachineType[]>("GET", "/machine-types"),
  // Includes hidden machine types, for showing the size of VMs created before a machine type was hidden.
  allMachineTypes: () => data<MachineType[]>("GET", "/machine-types?includeDisabled=true"),
  customMachineType: () => data<CustomMachineTypeSettings>("GET", "/machine-types/custom"),

  networks: (projectId: string) => data<Network[]>("GET", `/projects/${projectId}/networks`),
  // The subnets are created with the VPC; if one fails, the API removes the VPC again.
  createNetwork: (projectId: string, network: { name: string; cidr: string; subnets: SubnetInput[] }) =>
    data<Network & { subnets: Subnet[] }>("POST", `/projects/${projectId}/networks`, network),
  deleteNetwork: (projectId: string, networkId: string) =>
    request<void>("DELETE", `/projects/${projectId}/networks/${networkId}`),
  subnets: (projectId: string, networkId: string) =>
    data<Subnet[]>("GET", `/projects/${projectId}/networks/${networkId}/subnets`),
  createSubnet: (projectId: string, networkId: string, subnet: SubnetInput) =>
    data<Subnet>("POST", `/projects/${projectId}/networks/${networkId}/subnets`, subnet),
  deleteSubnet: (projectId: string, networkId: string, subnetId: string) =>
    request<void>("DELETE", `/projects/${projectId}/networks/${networkId}/subnets/${subnetId}`),

  images: (projectId: string) => data<Image[]>("GET", `/projects/${projectId}/images`),
  createImage: (projectId: string, image: CreateImageRequest) => data<Image>("POST", `/projects/${projectId}/images`, image),
  deleteImage: (projectId: string, imageId: string) => request<void>("DELETE", `/projects/${projectId}/images/${imageId}`),

  vms: (projectId: string) => data<VirtualMachine[]>("GET", `/projects/${projectId}/vms`),
  vm: (projectId: string, vmId: string) => data<VirtualMachineDetail>("GET", vmPath(projectId, vmId)),
  createVM: (projectId: string, vm: CreateVirtualMachineRequest) =>
    data<VirtualMachine>("POST", `/projects/${projectId}/vms`, vm),
  deleteVM: (projectId: string, vmId: string) => request<void>("DELETE", vmPath(projectId, vmId)),
  startVM: (projectId: string, vmId: string) => request<void>("POST", `${vmPath(projectId, vmId)}/start`),
  stopVM: (projectId: string, vmId: string) => request<void>("POST", `${vmPath(projectId, vmId)}/stop`),
  restartVM: (projectId: string, vmId: string) => request<void>("POST", `${vmPath(projectId, vmId)}/restart`),
  // Takes an ISO out of a stopped VM: CD-ROM 0 holds the install ISO, 1 the driver ISO.
  ejectCdrom: (projectId: string, vmId: string, index: 0 | 1) => request<void>("DELETE", `${vmPath(projectId, vmId)}/cdroms/${index}`),
  console: (projectId: string, vmId: string) => data<ConsoleCapability>("GET", `${vmPath(projectId, vmId)}/console`),
  bootLog: (projectId: string, vmId: string) => data<{ log: string }>("GET", `${vmPath(projectId, vmId)}/console/log`),

  securityGroups: (projectId: string) => data<SecurityGroup[]>("GET", `/projects/${projectId}/security-groups`),
  securityGroup: (projectId: string, id: string) => data<SecurityGroupDetail>("GET", `/projects/${projectId}/security-groups/${id}`),
  createSecurityGroup: (projectId: string, group: { name: string; description: string; networkId: string }) =>
    data<SecurityGroup>("POST", `/projects/${projectId}/security-groups`, group),
  deleteSecurityGroup: (projectId: string, id: string) => request<void>("DELETE", `/projects/${projectId}/security-groups/${id}`),
  // All of the rules are added, or none.
  addSecurityGroupRules: (projectId: string, groupId: string, rules: SecurityGroupRuleInput[]) =>
    data<SecurityGroupRule[]>("POST", `/projects/${projectId}/security-groups/${groupId}/rules`, { rules }),
  deleteSecurityGroupRule: (projectId: string, groupId: string, ruleId: string) =>
    request<void>("DELETE", `/projects/${projectId}/security-groups/${groupId}/rules/${ruleId}`),
  setVMSecurityGroups: (projectId: string, vmId: string, securityGroupIds: string[]) =>
    data<SecurityGroupRef[]>("PUT", `${vmPath(projectId, vmId)}/security-groups`, { securityGroupIds }),

  containers: (projectId: string) => data<Container[]>("GET", `/projects/${projectId}/containers`),
  container: (projectId: string, id: string) => data<Container>("GET", containerPath(projectId, id)),
  createContainer: (projectId: string, container: ContainerInput) => data<Container>("POST", `/projects/${projectId}/containers`, container),
  deleteContainer: (projectId: string, id: string) => request<void>("DELETE", containerPath(projectId, id)),
  startContainer: (projectId: string, id: string) => request<void>("POST", `${containerPath(projectId, id)}/start`),
  stopContainer: (projectId: string, id: string) => request<void>("POST", `${containerPath(projectId, id)}/stop`),
  restartContainer: (projectId: string, id: string) => request<void>("POST", `${containerPath(projectId, id)}/restart`),
  setContainerImage: (projectId: string, id: string, image: string) => request<void>("PUT", `${containerPath(projectId, id)}/image`, { image }),
  setContainerSecurityGroups: (projectId: string, id: string, securityGroupIds: string[]) =>
    data<Container>("PUT", `${containerPath(projectId, id)}/security-groups`, { securityGroupIds }),
  // The response goes on until the current run ends or signal cancels it.
  containerLogs: (projectId: string, id: string, signal: AbortSignal) =>
    send("GET", `${containerPath(projectId, id)}/logs?follow=1`, undefined, signal),

  loadBalancers: (projectId: string) => data<LoadBalancer[]>("GET", `/projects/${projectId}/load-balancers`),
  loadBalancer: (projectId: string, id: string) => data<LoadBalancer>("GET", `/projects/${projectId}/load-balancers/${id}`),
  createLoadBalancer: (projectId: string, body: { name: string; subnetId: string; listeners: LoadBalancerListenerInput[] }) =>
    data<LoadBalancer>("POST", `/projects/${projectId}/load-balancers`, body),
  replaceListeners: (projectId: string, id: string, listeners: LoadBalancerListenerInput[]) =>
    data<LoadBalancer>("PUT", `/projects/${projectId}/load-balancers/${id}/listeners`, { listeners }),
  deleteLoadBalancer: (projectId: string, id: string) => request<void>("DELETE", `/projects/${projectId}/load-balancers/${id}`),
  floatingIps: (projectId: string) => data<FloatingIP[]>("GET", `/projects/${projectId}/floating-ips`),
  allocateFloatingIp: (projectId: string) => data<FloatingIP>("POST", `/projects/${projectId}/floating-ips`),
  releaseFloatingIp: (projectId: string, id: string) => request<void>("DELETE", `/projects/${projectId}/floating-ips/${id}`),
  attachFloatingIp: (projectId: string, id: string, target: { type: FloatingIPTargetType; id: string }) =>
    data<FloatingIP>("PUT", `/projects/${projectId}/floating-ips/${id}/target`, target),
  detachFloatingIp: (projectId: string, id: string) => data<FloatingIP>("DELETE", `/projects/${projectId}/floating-ips/${id}/target`),

  volumes: (projectId: string) => data<Volume[]>("GET", `/projects/${projectId}/volumes`),
  volume: (projectId: string, volumeId: string) => data<Volume>("GET", `/projects/${projectId}/volumes/${volumeId}`),
  // vmId attaches the new volume right away.
  createVolume: (projectId: string, volume: NewVolume & { vmId?: string }) =>
    data<Volume>("POST", `/projects/${projectId}/volumes`, volume),
  deleteVolume: (projectId: string, volumeId: string) => request<void>("DELETE", `/projects/${projectId}/volumes/${volumeId}`),
  attachVolume: (projectId: string, volumeId: string, vmId: string) =>
    request<void>("POST", `/projects/${projectId}/volumes/${volumeId}/attach`, { vmId }),
  detachVolume: (projectId: string, volumeId: string) => request<void>("POST", `/projects/${projectId}/volumes/${volumeId}/detach`),
  // A volume made from a snapshot has the snapshot's size.
  createVolumeFromSnapshot: (projectId: string, input: { name: string; snapshotId: string; vmId?: string }) =>
    data<Volume>("POST", `/projects/${projectId}/volumes`, input),
  snapshots: (projectId: string) => data<Snapshot[]>("GET", `/projects/${projectId}/snapshots`),
  snapshot: (projectId: string, snapshotId: string) => data<Snapshot>("GET", `/projects/${projectId}/snapshots/${snapshotId}`),
  createSnapshot: (projectId: string, input: { name: string; volumeId: string }) =>
    data<Snapshot>("POST", `/projects/${projectId}/snapshots`, input),
  deleteSnapshot: (projectId: string, snapshotId: string) => request<void>("DELETE", `/projects/${projectId}/snapshots/${snapshotId}`),
  revertVolume: (projectId: string, volumeId: string, snapshotId: string) =>
    request<Volume>("POST", `/projects/${projectId}/volumes/${volumeId}/revert`, { snapshotId }),
  cancelRevert: (projectId: string, volumeId: string) => request<void>("DELETE", `/projects/${projectId}/volumes/${volumeId}/revert`),
  createRootDiskSnapshot: (projectId: string, input: { name: string; vmId: string }) =>
    data<Snapshot>("POST", `/projects/${projectId}/snapshots`, input),
  revertVM: (projectId: string, vmId: string, snapshotId: string) =>
    request<VirtualMachine>("POST", `${vmPath(projectId, vmId)}/revert`, { snapshotId }),
  cancelVMRevert: (projectId: string, vmId: string) => request<void>("DELETE", `${vmPath(projectId, vmId)}/revert`),

  admin: {
    machineTypes: () => data<MachineType[]>("GET", "/admin/machine-types"),
    createMachineType: (machineType: MachineTypeInput) => data<MachineType>("POST", "/admin/machine-types", machineType),
    updateMachineType: (id: string, update: Partial<MachineTypeInput> & { enabled?: boolean }) =>
      data<MachineType>("PATCH", `/admin/machine-types/${id}`, update),
    deleteMachineType: (id: string) => request<void>("DELETE", `/admin/machine-types/${id}`),
    updateCustomMachineType: (settings: CustomMachineTypeSettings) =>
      data<CustomMachineTypeSettings>("PUT", "/admin/machine-types/custom", settings),
    images: () => data<Image[]>("GET", "/admin/images"),
    createImage: (image: CreateImageRequest) => data<Image>("POST", "/admin/images", image),
    deleteImage: (id: string) => request<void>("DELETE", `/admin/images/${id}`),
    users: () => data<User[]>("GET", "/admin/users"),
    createUser: (user: { id: string; displayName: string; role: Role; projectIds: string[] }) =>
      data<{ user: User; temporaryPassword: string }>("POST", "/admin/users", user),
    updateUser: (id: string, update: { displayName?: string; role?: Role; disabled?: boolean }) => data<User>("PATCH", `/admin/users/${id}`, update),
    resetPassword: (id: string) => data<{ temporaryPassword: string }>("POST", `/admin/users/${id}/reset-password`),
    projects: () => data<ProjectSummary[]>("GET", "/admin/projects"),
    project: (id: string) => data<ProjectSummary>("GET", `/admin/projects/${encodeURIComponent(id)}`),
    createProject: (project: { id: string; name: string; description: string }) => data<ProjectSummary>("POST", "/admin/projects", project),
    updateProject: (id: string, update: { name: string; description: string }) => data<ProjectSummary>("PATCH", `/admin/projects/${id}`, update),
    members: (id: string) => data<ProjectMember[]>("GET", `/admin/projects/${encodeURIComponent(id)}/members`),
    addMembers: (id: string, userIds: string[]) => request<void>("POST", `/admin/projects/${id}/members`, { userIds }),
    removeMember: (id: string, userId: string) => request<void>("DELETE", `/admin/projects/${id}/members/${userId}`),
  },
};

function streamURL(path: string): string {
  const base = new URL(apiBaseUrl || window.location.origin, window.location.origin);
  base.protocol = base.protocol === "https:" ? "wss:" : "ws:";
  base.pathname = `/api/v1${path}`;
  base.search = "";
  base.hash = "";
  return base.toString();
}

export const consoleStreamURL = (projectId: string, vmId: string) => streamURL(`${vmPath(projectId, vmId)}/console/stream`);
export const screenStreamURL = (projectId: string, vmId: string) => streamURL(`${vmPath(projectId, vmId)}/vnc`);
export const containerConsoleURL = (projectId: string, id: string) => streamURL(`${containerPath(projectId, id)}/console/stream`);

// The API closes a console session with this code when another session takes the console over.
export const CONSOLE_REPLACED_CLOSE_CODE = 4001;
// The API closes a container's console with this code when its image has no shell.
export const CONSOLE_NO_SHELL_CLOSE_CODE = 4404;

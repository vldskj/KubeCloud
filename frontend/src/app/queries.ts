import { useQueries, useQuery } from "@tanstack/react-query";
import { api } from "../api";
import type { MachineType, Image, Network, Subnet, Snapshot, VirtualMachine, Volume } from "../api";

// How often lists that reflect cluster state are refreshed.
export const LIST_REFRESH_MS = 15000;
// Faster refresh while something is changing (VM starting, image importing).
export const BUSY_REFRESH_MS = 4000;

export const keys = {
  projects: ["projects"] as const,
  machineTypes: ["machine-types"] as const,
  allMachineTypes: ["machine-types", "all"] as const,
  customMachineType: ["machine-types", "custom"] as const,
  health: ["health"] as const,
  preflight: ["preflight"] as const,
  vms: (projectId: string) => ["vms", projectId] as const,
  vm: (projectId: string, vmId: string) => ["vm", projectId, vmId] as const,
  images: (projectId: string) => ["images", projectId] as const,
  networks: (projectId: string) => ["networks", projectId] as const,
  subnets: (projectId: string, networkId: string) => ["subnets", projectId, networkId] as const,
  securityGroups: (projectId: string) => ["security-groups", projectId] as const,
  securityGroup: (projectId: string, id: string) => ["security-groups", projectId, id] as const,
  floatingIps: (projectId: string) => ["floating-ips", projectId] as const,
  loadBalancers: (projectId: string) => ["load-balancers", projectId] as const,
  loadBalancer: (projectId: string, id: string) => ["load-balancers", projectId, id] as const,
  containers: (projectId: string) => ["containers", projectId] as const,
  container: (projectId: string, id: string) => ["containers", projectId, id] as const,
  volumes: (projectId: string) => ["volumes", projectId] as const,
  snapshots: (projectId: string) => ["snapshots", projectId] as const,
  adminMachineTypes: ["admin", "machine-types"] as const,
  adminImages: ["admin", "images"] as const,
  me: ["me"] as const,
  adminUsers: ["admin", "users"] as const,
  adminProjects: ["admin", "projects"] as const,
  adminProject: (projectId: string) => ["admin", "projects", projectId] as const,
  adminMembers: (projectId: string) => ["admin", "projects", projectId, "members"] as const,
};

const busyVMStatuses = new Set(["Provisioning", "Importing", "Starting", "Stopping", "Reverting"]);

export function isVMBusy(status: string) {
  return busyVMStatuses.has(status);
}

export function useProjects() {
  return useQuery({ queryKey: keys.projects, queryFn: api.projects, staleTime: 60000 });
}

export function useMachineTypes() {
  return useQuery({ queryKey: keys.machineTypes, queryFn: api.machineTypes, staleTime: 30000 });
}

// useAllMachineTypes includes hidden machine types: use it to describe existing VMs, and useMachineTypes to create new ones.
export function useAllMachineTypes() {
  return useQuery({ queryKey: keys.allMachineTypes, queryFn: api.allMachineTypes, staleTime: 30000 });
}

export function useVMs(projectId: string) {
  return useQuery({
    queryKey: keys.vms(projectId),
    queryFn: () => api.vms(projectId),
    enabled: projectId !== "",
    refetchInterval: (query) =>
      (query.state.data ?? []).some((vm: VirtualMachine) => isVMBusy(vm.status)) ? BUSY_REFRESH_MS : LIST_REFRESH_MS,
  });
}

const busyVolumeStatuses = new Set(["Creating", "Attaching", "Detaching", "Reverting"]);

export function isVolumeBusy(status: string) {
  return busyVolumeStatuses.has(status);
}

export function useVolumes(projectId: string) {
  return useQuery({
    queryKey: keys.volumes(projectId),
    queryFn: () => api.volumes(projectId),
    enabled: projectId !== "",
    refetchInterval: (query) =>
      (query.state.data ?? []).some((volume: Volume) => isVolumeBusy(volume.status)) ? BUSY_REFRESH_MS : LIST_REFRESH_MS,
  });
}

export function useImages(projectId: string) {
  return useQuery({
    queryKey: keys.images(projectId),
    queryFn: () => api.images(projectId),
    enabled: projectId !== "",
    refetchInterval: (query) =>
      (query.state.data ?? []).some((image: Image) => (image.status === "Importing" || image.status === "Uploading")) ? BUSY_REFRESH_MS : false,
  });
}

// whileSettingUp refetches every 5 seconds while kube-ovn is still setting up a VPC or subnet in the list, and
// every 15 while one is Failed or Missing: kube-ovn retries failures, and a record is Missing for a moment
// between being saved and being applied.
export function whileSettingUp(query: { state: { data?: { status: string }[] } }) {
  const statuses = query.state.data?.map((item) => item.status) ?? [];
  if (statuses.includes("Provisioning")) {
    return 5000;
  }
  return statuses.includes("Failed") || statuses.includes("Missing") ? 15000 : false;
}

export function useNetworks(projectId: string) {
  return useQuery({
    queryKey: keys.networks(projectId),
    queryFn: () => api.networks(projectId),
    refetchInterval: whileSettingUp,
    enabled: projectId !== "",
  });
}

// useAllSubnets loads the subnets of every VPC of a project, keyed by VPC ID.
export function useAllSubnets(projectId: string, networks: Network[] | undefined) {
  const results = useQueries({
    queries: (networks ?? []).map((network) => ({
      queryKey: keys.subnets(projectId, network.id),
      queryFn: () => api.subnets(projectId, network.id),
      refetchInterval: whileSettingUp,
    })),
  });
  const byNetwork = new Map<string, Subnet[]>();
  const byId = new Map<string, Subnet>();
  (networks ?? []).forEach((network, index) => {
    const subnets = results[index]?.data ?? [];
    byNetwork.set(network.id, subnets);
    subnets.forEach((subnet) => byId.set(subnet.id, subnet));
  });
  // error is the first failed subnet request; its VPC then shows no subnets, so callers that list subnets say so.
  return { byNetwork, byId, loading: results.some((result) => result.isLoading), error: results.find((result) => result.isError)?.error };
}

// useCustomMachineType says whether users may enter a VM size, and up to which size.
export function useCustomMachineType() {
  return useQuery({ queryKey: keys.customMachineType, queryFn: api.customMachineType, staleTime: 30000 });
}

// machineTypeName names a VM's machine type, or says the size was entered (customLabel).
export function machineTypeName(vm: VirtualMachine, machineTypes: Map<string, MachineType>, customLabel: string) {
  if (!vm.machineTypeId) {
    return customLabel;
  }
  return machineTypes.get(vm.machineTypeId)?.name ?? vm.machineTypeId;
}

export function machineTypeMap(machineTypes: MachineType[] | undefined) {
  return new Map((machineTypes ?? []).map((machineType) => [machineType.id, machineType]));
}

// useVPCNetworking says whether this cluster can put VMs in VPCs. Until the API answers it says yes, as the API
// still refuses what it cannot do.
export function useVPCNetworking() {
  return useHealth().data?.vpcNetworking !== false;
}

// usePublicSubnets says whether public subnets can get out on this cluster, on the same terms.
export function usePublicSubnets() {
  return useHealth().data?.publicSubnets !== false;
}

// useFloatingIPsOn says whether floating IPs are set up on this cluster, on the same terms.
export function useFloatingIPsOn() {
  return useHealth().data?.floatingIps !== false;
}

export function useSecurityGroups(projectId: string) {
  return useQuery({
    queryKey: keys.securityGroups(projectId),
    queryFn: () => api.securityGroups(projectId),
    enabled: projectId !== "",
    refetchInterval: LIST_REFRESH_MS,
  });
}

export function useFloatingIPs(projectId: string) {
  return useQuery({
    queryKey: keys.floatingIps(projectId),
    queryFn: () => api.floatingIps(projectId),
    enabled: projectId !== "",
    refetchInterval: (query) => ((query.state.data ?? []).some((ip) => ip.status === "Provisioning") ? BUSY_REFRESH_MS : LIST_REFRESH_MS),
  });
}

export function useLoadBalancers(projectId: string) {
  return useQuery({
    queryKey: keys.loadBalancers(projectId),
    queryFn: () => api.loadBalancers(projectId),
    enabled: projectId !== "",
    refetchInterval: (query) => ((query.state.data ?? []).some((lb) => lb.status !== "Ready") ? BUSY_REFRESH_MS : LIST_REFRESH_MS),
  });
}

// useContainersOn says whether this cluster can run containers, undefined until the API answers.
export function useContainersOn() {
  const health = useHealth().data;
  return health && health.containers === true;
}

const changingContainerStatuses = new Set(["Creating", "Restarting", "Stopping", "Deleting"]);

export function useContainers(projectId: string) {
  const on = useContainersOn() === true;
  return useQuery({
    queryKey: keys.containers(projectId),
    queryFn: () => api.containers(projectId),
    enabled: projectId !== "" && on,
    refetchInterval: (query) => ((query.state.data ?? []).some((c) => changingContainerStatuses.has(c.status)) ? BUSY_REFRESH_MS : LIST_REFRESH_MS),
  });
}

// useContainer refreshes often: a container that ends and starts again changes within seconds.
export function useContainer(projectId: string, id: string) {
  return useQuery({ queryKey: keys.container(projectId, id), queryFn: () => api.container(projectId, id), refetchInterval: BUSY_REFRESH_MS });
}

// useLoadBalancer refreshes often: a target's state changes within seconds.
export function useLoadBalancer(projectId: string, id: string) {
  return useQuery({
    queryKey: keys.loadBalancer(projectId, id),
    queryFn: () => api.loadBalancer(projectId, id),
    refetchInterval: BUSY_REFRESH_MS,
  });
}

// useSnapshotsOn says whether this cluster serves snapshots. Unlike the others it stays off until the API says
// so: a cluster without them cannot take any.
export function useSnapshotsOn() {
  return useHealth().data?.snapshots === true;
}

export function useSnapshots(projectId: string, enabled = true) {
  return useQuery({
    queryKey: keys.snapshots(projectId),
    queryFn: () => api.snapshots(projectId),
    enabled: projectId !== "" && enabled,
    refetchInterval: (query) =>
      (query.state.data ?? []).some((s: Snapshot) => s.status === "Creating") ? BUSY_REFRESH_MS : LIST_REFRESH_MS,
  });
}

function useHealth() {
  return useQuery({ queryKey: keys.health, queryFn: api.health, refetchInterval: 30000, retry: 0 });
}

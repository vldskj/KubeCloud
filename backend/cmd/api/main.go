package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/config"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/httpapi"
	"github.com/vldskj/fjord-cloud/backend/internal/imageprobe"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	"github.com/vldskj/fjord-cloud/backend/internal/store"
)

func main() {
	cfg := config.Load()
	db, err := store.NewPostgres(cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("database setup failed: %v", err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.ApplySchema(ctx); err != nil {
		log.Fatalf("database schema setup failed: %v", err)
	}
	if err := httpapi.EnsureFirstAdmin(ctx, db, cfg.BootstrapAdminPassword, cfg.BootstrapAdminKeepPassword); err != nil {
		log.Fatalf("first admin: %v", err)
	}

	reservedCIDRs, err := cfg.ReservedPrefixes()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	imageAllowedCIDRs, err := cfg.ImageAllowedPrefixes()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	prober := imageprobe.New(reservedCIDRs, imageAllowedCIDRs)
	go backfillImageSizes(db, prober)
	handler := httpapi.NewRouterWithDependencies(httpapi.Dependencies{Version: cfg.Version, Store: db, ReservedCIDRs: reservedCIDRs, ImageProber: prober})
	accountOptions := httpapi.AccountOptions{SecureCookie: cfg.CookieSecure, Audit: db}
	if cfg.KubeVirtEnabled {
		applier, err := kubevirt.NewDynamicApplier(cfg.KubeconfigPath)
		if err != nil {
			log.Fatalf("kubevirt applier setup failed: %v", err)
		}
		statusReader, err := kubevirt.NewDynamicStatusReader(cfg.KubeVirtNamespace, cfg.KubeVirtStorageClassName, cfg.KubeconfigPath)
		if err != nil {
			log.Fatalf("kubevirt status reader setup failed: %v", err)
		}
		consoleStreamer, err := kubevirt.NewConsoleStreamer(cfg.KubeVirtNamespace, cfg.KubeconfigPath)
		if err != nil {
			log.Fatalf("kubevirt console streamer setup failed: %v", err)
		}
		bootLogReader, err := kubevirt.NewKubernetesBootLogReader(cfg.KubeVirtNamespace, cfg.KubeconfigPath)
		if err != nil {
			log.Fatalf("kubevirt boot log reader setup failed: %v", err)
		}
		uploader, err := kubevirt.NewDynamicUploader(cfg.KubeVirtNamespace, cfg.KubeconfigPath, cfg.CDIUploadProxyURL)
		if err != nil {
			log.Fatalf("image uploader setup failed: %v", err)
		}
		uploadMaxBytes, err := cfg.ImageUploadMaxBytes()
		if err != nil {
			log.Fatalf("config: %v", err)
		}
		uploads := httpapi.NewUploadTable()
		imageCache := kubevirt.NewImageCache(cfg.KubeVirtNamespace, cfg.KubeVirtStorageClassName, cfg.KubeVirtDiskAccessMode, applier, statusReader, db,
			httpapi.NewImageSnapshotSource(db, statusReader)).WithUploads(uploads, time.Now())
		go imageCache.Run(context.Background(), 15*time.Second)
		provisioner := kubevirt.NewProvisioner(cfg.KubeVirtNamespace, cfg.KubeVirtStorageClassName, applier)
		vmDNSServers, err := cfg.VMDNSServerList()
		if err != nil {
			log.Fatalf("config: %v", err)
		}
		provisioner.SetSubnetDNSServers(vmDNSServers)
		diskAccessMode, err := cfg.DiskAccessMode()
		if err != nil {
			log.Fatalf("config: %v", err)
		}
		provisioner.SetDiskAccessMode(diskAccessMode)
		provisioner.SetSnapshotClass(cfg.SnapshotClass)
		deps := httpapi.Dependencies{
			Version:             cfg.Version,
			Store:               db,
			Provisioner:         provisioner,
			StatusReader:        statusReader,
			ConsoleStreamer:     consoleStreamer,
			ReservedCIDRs:       reservedCIDRs,
			ImageProber:         prober,
			BootLogReader:       bootLogReader,
			ImageCache:          imageCache,
			ImageUploader:       uploader,
			ImageUploads:        uploads,
			ImageUploadMaxBytes: uploadMaxBytes,
			// The status reader also works out volumes' status.
			VolumeStateReader: statusReader,
			// And snapshots'; /api/v1/health reports whether the cluster serves them.
			SnapshotStateReader: statusReader,
		}
		accountOptions.ProjectLeftovers = func(ctx context.Context, projectID string) ([]string, error) {
			return statusReader.ProjectLeftovers(ctx, cfg.KubernetesNamespace, projectID)
		}
		if cfg.NetworkProvisioningEnabled {
			if err := cfg.CheckEgressMode(); err != nil {
				log.Fatalf("config: %v", err)
			}
			networkProvisioner := kubevirt.NewNetworkProvisioner(cfg.KubeVirtNamespace, cfg.OVNExternalNetwork, applier)
			deps.NetworkProvisioner = networkProvisioner
			deps.NetworkStatusReader = statusReader
			// Before anything writes a subnet's reserved addresses, which would otherwise lose those of load
			// balancers, DNS servers and containers.
			networkProvisioner.UseLoadBalancers(cfg.LoadBalancerImage, db.ListSubnetReservedIPs)
			dnsImage, dnsAddress, err := cfg.VPCDNS()
			if err != nil {
				log.Fatalf("config: %v", err)
			}
			// Before anything writes a VPC's routes, which would otherwise lose the DNS server's.
			networkProvisioner.UseVPCDNS(dnsImage, cfg.EgressGatewayImage, dnsAddress, vmDNSServers)
			networkProvisioner.UseVPCDNSLookup(db.VPCDNSAddress)
			provisioner.SetVPCDNSAddress(dnsAddress)
			deps.VPCDNS = dnsImage != ""
			log.Printf("vpc dns: image=%q address=%s", dnsImage, dnsAddress)
			// Before serving, so VPCs from before security groups have their default group in the cluster when a
			// VM is attached to it. A failure leaves the groups as they were; the API is still useful.
			syncCtx, cancelSync := context.WithTimeout(context.Background(), time.Minute)
			if err := networkProvisioner.SyncSecurityGroups(syncCtx, securityGroupsToSync(db.ListAllSecurityGroups, db.ListAllLoadBalancers)); err != nil {
				log.Printf("sync security groups: %v", err)
			}
			cancelSync()
			if cfg.EgressMode == kubevirt.EgressNode {
				blocked, err := cfg.EgressBlockedList()
				if err != nil {
					log.Fatalf("config: %v", err)
				}
				// The DNS servers VPC VMs are given stay reachable even inside a blocked range.
				networkProvisioner.UseNodeEgress(cfg.EgressGatewayImage, blocked, vmDNSServers)
				// No external network to look up: public subnets are always available.
				log.Printf("network provisioning enabled: node egress through %s, blocking %v except DNS to %v", cfg.EgressGatewayImage, blocked, vmDNSServers)
			} else {
				deps.OVNExternalNetwork = cfg.OVNExternalNetwork
				log.Printf("network provisioning enabled: externalNetwork=%s", cfg.OVNExternalNetwork)
			}
			deps.FloatingIPRanges, err = cfg.FloatingIPRanges()
			if err != nil {
				log.Fatalf("config: %v", err)
			}
			deps.FloatingIPNetwork = cfg.OVNExternalNetwork
			networkProvisioner.UseFloatingIPs(db.ListNetworkFloatingIPs)
			// After the egress mode is set, which decides the gateway. Without a range there may still be
			// attached addresses from before it was removed.
			syncCtx, cancelSync = context.WithTimeout(context.Background(), time.Minute)
			if err := networkProvisioner.SyncFloatingIPs(syncCtx, db.ListFloatingIPNetworks); err != nil {
				log.Printf("sync floating ips: %v", err)
			}
			cancelSync()
			// Containers need a VPC: the default pod network leads to the cluster.
			containers, err := kubevirt.NewContainerCluster(kubevirt.ContainerConfig{
				Namespace: cfg.ContainerNamespace, NetworkNamespace: cfg.KubeVirtNamespace, RuntimeClass: cfg.ContainerRuntimeClass,
				DNSServers: vmDNSServers, VPCDNSAddress: dnsAddress,
			}, cfg.KubeconfigPath)
			if err != nil {
				log.Fatalf("container setup failed: %v", err)
			}
			deps.Containers = containers
			// Links to control planes use the images of load balancers and DNS servers, which are set above.
			versions, maxClusters, err := cfg.Kubernetes()
			if err != nil {
				log.Fatalf("config: %v", err)
			}
			controlPlanes, err := kubevirt.NewControlPlanes(cfg.KubernetesNamespace, cfg.KubeconfigPath)
			if err != nil {
				log.Fatalf("kubernetes setup failed: %v", err)
			}
			deps.Kubernetes = &httpapi.Kubernetes{Store: db, ControlPlanes: controlPlanes, Tenants: controlPlanes, Links: networkProvisioner,
				Workers: kubevirt.NewKubernetesWorkers(provisioner, statusReader, cfg.KubernetesWorkerImage), Versions: versions, MaxClusters: maxClusters}
			log.Printf("kubernetes clusters: versions=%v", versions)
			go deleteLeftoverFloatingIPs(networkProvisioner, db, time.Minute)
			log.Printf("floating ips: range=%q", cfg.FloatingIPRange)
		} else {
			deps.VPCNetworkingUnavailable = true
			log.Printf("network provisioning disabled: VPCs and subnets cannot be created, and VMs use the default pod network")
		}
		var loadBalancers *httpapi.LoadBalancerSync
		var dns *httpapi.VPCDNSSync
		var containers *httpapi.ContainerSync
		var kubernetes *httpapi.KubernetesSync
		handler, loadBalancers, dns, containers, kubernetes = httpapi.NewRouterWithSyncs(deps)
		if cfg.NetworkProvisioningEnabled {
			go containers.Run(context.Background(), 10*time.Second)
			go kubernetes.Run(context.Background(), 5*time.Second)
			go loadBalancers.Run(context.Background(), 15*time.Second)
			go dns.Run(context.Background(), 5*time.Second)
		}
		log.Printf("kubevirt provisioning enabled: namespace=%s storageClass=%s", cfg.KubeVirtNamespace, cfg.KubeVirtStorageClassName)
	}

	go func() {
		for ; ; time.Sleep(24 * time.Hour) {
			if err := db.DeleteOldAudit(context.Background(), time.Now().AddDate(-1, 0, 0)); err != nil {
				log.Printf("delete old audit log: %v", err)
			}
		}
	}()

	server := &http.Server{
		Addr:    cfg.Addr,
		Handler: httpapi.WithAccounts(handler, db, accountOptions),
	}

	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		log.Fatalf("listen on %s: %v", cfg.Addr, err)
	}
	stopping, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	log.Printf("fjord api listening on %s", cfg.Addr)
	if err := serve(stopping, server, listener, drainTimeout); err != nil {
		log.Fatalf("api server failed: %v", err)
	}
}

// drainTimeout is how long changes under way get to finish when the pod is told to stop. The pod's
// terminationGracePeriodSeconds in deploy/dev/fjord.yaml leaves room for it.
const drainTimeout = 75 * time.Second

// serve answers on listener until ctx ends, then stops taking requests and lets the changes under way finish, for
// at most drain: a change cut off by a restart would leave its record and the cluster apart. Reads end at once, as a
// followed container log or a console would otherwise hold the restart up for the whole drain.
func serve(ctx context.Context, server *http.Server, listener net.Listener, drain time.Duration) error {
	reads, endReads := context.WithCancel(context.Background())
	defer endReads()
	handler := server.Handler
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			readCtx, cancel := context.WithCancel(r.Context())
			defer cancel()
			stop := context.AfterFunc(reads, cancel)
			defer stop()
			r = r.WithContext(readCtx)
		}
		handler.ServeHTTP(w, r)
	})
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	log.Printf("stopping: ending reads, letting changes under way finish")
	endReads()
	draining, cancel := context.WithTimeout(context.Background(), drain)
	defer cancel()
	if err := server.Shutdown(draining); err != nil {
		return fmt.Errorf("finish requests under way: %w", err)
	}
	if err := <-served; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// securityGroupsToSync lists the users' groups and the load balancers' own. The sync deletes every group it is
// not given, so an error in either list is one for both.
func securityGroupsToSync(
	groups func(context.Context) ([]domain.SecurityGroupDetail, error),
	loadBalancers func(context.Context) ([]domain.LoadBalancer, error),
) func(context.Context) ([]domain.SecurityGroupDetail, error) {
	return func(ctx context.Context) ([]domain.SecurityGroupDetail, error) {
		all, err := groups(ctx)
		if err != nil {
			return nil, err
		}
		lbs, err := loadBalancers(ctx)
		if err != nil {
			return nil, err
		}
		for _, lb := range lbs {
			all = append(all, lb.SecurityGroup())
		}
		return all, nil
	}
}

// deleteLeftoverFloatingIPs keeps removing floating IPs from the cluster that the database does not have.
func deleteLeftoverFloatingIPs(provisioner *kubevirt.NetworkProvisioner, db *store.Postgres, every time.Duration) {
	for range time.Tick(every) {
		ctx, cancel := context.WithTimeout(context.Background(), every)
		if err := provisioner.DeleteLeftoverFloatingIPs(ctx, db.ListFloatingIPNetworks); err != nil {
			log.Printf("delete leftover floating ips: %v", err)
		}
		cancel()
	}
}

// backfillImageSizes probes images registered before sizes were recorded, so VM creation can check them.
func backfillImageSizes(db *store.Postgres, prober *imageprobe.Prober) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	images, err := db.ListImagesWithoutVirtualSize(ctx)
	if err != nil {
		log.Printf("image size backfill: list images: %v", err)
		return
	}
	for _, image := range images {
		size, err := prober.VirtualSize(ctx, image.SourceURL)
		if err != nil {
			log.Printf("image size backfill: %s: %v", image.ID, err)
			continue
		}
		if err := db.SetImageVirtualSize(ctx, image.ID, size); err != nil {
			log.Printf("image size backfill: %s: save: %v", image.ID, err)
			continue
		}
		log.Printf("image size backfill: %s is %d bytes", image.ID, size)
	}
}

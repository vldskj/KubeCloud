-- Rows here exist only on the version with ISO installs: VMs that still have an ISO in a CD-ROM. An older version
-- deleting one would leave the CD-ROM's copy of the ISO behind, and could not take it out.
-- An older version ignores the new virtual_machines columns otherwise: it reads, starts and stops these VMs as
-- they are in the cluster, and shows the install ISO as their image.
-- On the older version, do not make an image from these VMs: it takes the install ISO's firmware (bios), so an
-- image of a UEFI VM would not boot, and rolling forward does not correct that image. Deleting such a VM there
-- leaves its <vm>-cdrom-N DataVolumes behind; delete them by hand.
SELECT id, name FROM virtual_machines
WHERE install_iso_attached OR driver_iso_image_id IS NOT NULL;

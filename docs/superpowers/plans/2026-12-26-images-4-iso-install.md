# ISO 설치 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 설치 ISO(와 Windows 드라이버 ISO)로 빈 루트 디스크에 OS를 설치하는 가상 머신을 만들고, 꺼진 뒤 CD-ROM을 뺀다. Windows·EFI 가상 머신에 맞는 장치를 붙인다.

**Architecture:** 가상 머신 만들기 요청의 `boot`가 있으면 루트 디스크는 빈 DataVolume, 설치 ISO와 드라이버 ISO는 이미지 캐시를 복제한 DataVolume `<vm>-cdrom-0`/`-1`(SATA CD-ROM)이다. CD-ROM DataVolume은 루트 디스크처럼 따로 만들고 직접 지운다(`dataVolumeTemplates`에서 뺀 DataVolume을 KubeVirt가 지우는 코드는 kubevirt@v1.9.1 `pkg/virt-controller/watch/vm/vm.go:512-560`에 없다 — 그 함수만 확인). 가상 머신은 `os_type`, `firmware`를 저장하고 매니페스트가 그 값으로 EFI·Windows 장치를 고른다.

**Tech Stack:** Go(pgx, client-go dynamic), React/TS, KubeVirt v1.9.1, CDI v1.66.1.

**Spec:** `docs/superpowers/specs/2026-12-24-images-design.md` §6.5, §6.6, §6.7(기본 탭), §6.8(만들기·볼륨 탭), §8. 화면은 캔버스 `project/VMCreate.dc.html`(ISO 탭).

## Global Constraints

- 요청: `"boot": {"iso": "<이미지 ID>", "driverIso": "<이미지 ID 또는 빈값>", "osType": "linux|windows"}`, `imageId` 대신. 둘 다 주거나 둘 다 없으면 400.
- 설치·드라이버 ISO: `format = 'iso'`, `status = 'Ready'`, `cache_status = 'Ready'`(복제 원본). 아니면 `400 IMAGE_NOT_ISO` / `409 IMAGE_NOT_READY`(기존 코드). 드라이버 ISO는 설치 ISO와 달라야 한다.
- 루트 디스크: `source.blank`, 크기는 머신 타입(또는 직접 입력), virtio, `bootOrder: 1`. CD-ROM: `cdrom: {bus: sata}`, 설치 ISO `bootOrder: 2`, 드라이버 ISO 부팅 순서 없음. cloud-init 없음(요청에 있어도 무시).
- `virtual_machines.image_id` = 설치 ISO ID(NOT NULL 그대로). 새 열: `os_type text NOT NULL DEFAULT 'linux'`, `firmware text NOT NULL DEFAULT 'bios'`, `driver_iso_image_id text`, `install_iso_attached boolean NOT NULL DEFAULT false`. 기존 행은 이미지의 os_type/firmware로 한 번 채운다. 이미지 기반 가상 머신은 이미지 값을 복사한다. ISO 가상 머신의 펌웨어: windows → `efi`, linux → `bios`.
- 이미지 삭제 거절(사용 중)은 `driver_iso_image_id`도 센다.
- EFI: `firmware.bootloader.efi {secureBoot: true, persistent: true}`, `features.smm.enabled: true`, `devices.tpm {persistent: true}`. Windows: `features.hyperv`(relaxed, vapic, vpindex, spinlocks 8191, synic, synictimer direct, tlbflush, frequencies, reenlightenment, ipi, runtime, reset), `clock`(utc; timer hpet 끔, pit tickPolicy delay, rtc tickPolicy catchup, hyperv), `devices.inputs` USB tablet, `terminationGracePeriodSeconds: 3600`.
- CD-ROM 빼기: `DELETE /api/v1/projects/{projectID}/vms/{vmID}/cdroms/{0|1}`. 꺼져 있을 때만(`409 VM_RUNNING`), 없는 CD-ROM은 `404 CDROM_NOT_FOUND`. 디스크·볼륨을 VirtualMachine에서 빼고 DataVolume을 지운 뒤 `install_iso_attached=false` 또는 `driver_iso_image_id=NULL`.
- "이미지로 만들기"의 기본 OS·펌웨어는 가상 머신의 열에서 읽는다(지금은 가상 머신의 이미지에서 읽는다, `store/image.go:428`).
- 배포: KubeVirt CR `spec.configuration.vmStateStorageClass`(EFI·TPM 상태 보존용, Windows/EFI만 필요). 140.99는 CR이 저장소 밖이고 값이 없으며 기본 StorageClass도 없다(2026-12-26 19:05 실측). README에 적고, 적용은 CI 세션에 요청한다.
- 시험 ISO는 공개 Linux ISO만: Alpine virt 3.21.3 (`https://dl-cdn.alpinelinux.org/alpine/v3.21/releases/x86_64/alpine-virt-3.21.3-x86_64.iso`, 66,060,288바이트, 2026-12-26 HEAD 실측). 상용 OS ISO는 받거나 올리지 않는다.
- 화면 문구: 캔버스대로. 입력 형식·못 하는 이유·위험 경고만. 프런트엔드 파일은 손으로 고치고 prettier를 돌리지 않는다.

## Review Focus

1. 설치 ISO 이미지를 지우려 하면 그것으로 설치한 가상 머신이 있는 동안 거절(CD-ROM을 빼도). 드라이버 ISO도 붙어 있는 동안 거절. (Task 1 저장소 시험)
2. 실행 중 CD-ROM 빼기 → 409, 디스크·DataVolume 그대로. 두 번 빼기 → 404. (Task 3 시험)
3. ISO 가상 머신 삭제 → CD-ROM DataVolume도 지워진다(남은 PVC가 없다). (Task 2 provisioner 시험, Task 5 e2e)
4. 디스크 이미지로 만든 기존 가상 머신의 매니페스트는 그대로다(bios, cloud-init, bootOrder 없음). (Task 2 시험: 기존 매니페스트 시험 통과 + 비교 시험)
5. ISO 탭에서 고를 수 있는 것은 준비된 설치 ISO뿐이고, 디스크 이미지 탭에는 ISO가 없다. 드라이버 ISO 목록에 고른 설치 ISO는 없다. (Task 4 화면)

---

### Task 1: 저장소 — 가상 머신의 OS·펌웨어와 ISO 설치

**Files:** Modify `backend/internal/store/postgres.go`(스키마, `vmSelectColumns`, `scanVirtualMachine`, `CreateVirtualMachine`), `backend/internal/store/image.go`(사용 중 검사, `ImageFirmwareOfVM`), `backend/internal/domain/domain.go`. Test `backend/internal/store/iso_test.go`.

**Interfaces — Produces:**
- `domain.BootFromISO{ISO, DriverISO, OSType string}`; `CreateVirtualMachineInput.Boot *BootFromISO`.
- `domain.VirtualMachine` 새 필드: `OSType string \`json:"osType"\``, `Firmware string \`json:"firmware"\``, `DriverISOImageID string \`json:"driverIsoImageId,omitempty"\``, `InstallISOAttached bool \`json:"installIsoAttached"\``.
- `domain.VirtualMachineProvisioningPlan` 새 필드: `InstallISO *Image`, `DriverISO *Image`(ISO 설치일 때만).
- `store.ErrImageNotISO`; `func (p *Postgres) EjectCDROM(ctx, projectID, vmID string, index int) error` — 해당 CD-ROM이 없으면 `ErrNotFound`.

- [ ] Step 1: 실패하는 시험 — `TestCreateVirtualMachineFromISO`(boot linux: image_id = iso, os_type linux, firmware bios, install_iso_attached true, plan.InstallISO.ID = iso, plan.CloudInit nil), `TestWindowsISOVirtualMachineIsEFI`(osType windows + driverIso: firmware efi, DriverISOImageID 설정), `TestISOBootRefusals`(디스크 이미지를 iso로 → ErrImageNotISO, 준비 안 된 ISO → ErrImageNotReady, 같은 ISO를 드라이버로 → 오류, imageId와 boot 둘 다 → 오류), `TestImageVirtualMachineCopiesOSAndFirmware`, `TestISOImageInUseByInstalledVM`(CD-ROM을 빼도 설치 ISO 삭제 거절, 드라이버 ISO는 빼면 삭제 가능), `TestEjectCDROM`(두 번째는 ErrNotFound), `TestImageFirmwareOfISOVM`(windows ISO VM → windows, efi).
- [ ] Step 2: `go test ./internal/store/ -run 'ISO|CDROM|CopiesOSAndFirmware|FirmwareOfISO'` → FAIL.
- [ ] Step 3: 구현. 스키마는 기존처럼 `ADD COLUMN IF NOT EXISTS`, 채우기는 `UPDATE virtual_machines v SET os_type = i.os_type, firmware = i.firmware FROM images i WHERE i.id = v.image_id AND i.format = 'disk' AND (v.os_type, v.firmware) IS DISTINCT FROM (i.os_type, i.firmware)` — 한 번 돌아도 두 번 돌아도 같다.
- [ ] Step 4: 저장소 시험 전체 → PASS. Commit "Record a VM's OS and firmware, and let it install from an ISO".

### Task 2: 매니페스트와 provisioner

**Files:** Modify `backend/internal/kubevirt/manifest.go`, `backend/internal/kubevirt/provisioner.go`. Test `backend/internal/kubevirt/manifest_iso_test.go`.

**Interfaces — Consumes:** Task 1의 plan 필드. **Produces:** `Resources.CDROMs []map[string]any`; `CDROMName(vmID string, index int) string` = `<vm>-cdrom-<index>`; `func (p *Provisioner) EjectCDROM(ctx, vm domain.VirtualMachine, index int) error`; `DeleteVirtualMachine`이 CD-ROM DataVolume 둘도 지운다(없으면 무시).

- [ ] Step 1: 실패하는 시험 — `TestISOVirtualMachineManifest`(루트 DV `source.blank`; 디스크 순서 rootdisk(bootOrder 1, virtio), cdrom-0(sata, bootOrder 2), cdrom-1(sata, bootOrder 없음); 볼륨이 `<vm>-cdrom-0/1` DataVolume; `cloudInitNoCloud` 없음; CDROMs[0]의 source가 `pvc{namespace, image-<iso>}`이고 크기가 `domain.ImageCacheBytes(iso virtual size)`), `TestWindowsEFIManifest`(위 Global Constraints의 EFI·Windows 값이 그대로), `TestLinuxBIOSManifestUnchanged`(디스크 이미지 VM: firmware·features·clock·tpm·inputs 키 없음, terminationGracePeriodSeconds 없음), `TestDeleteRemovesCDROMs`, `TestEjectCDROM`(VirtualMachine 패치에서 그 디스크·볼륨이 빠지고 DataVolume 삭제).
- [ ] Step 2: FAIL 확인. Step 3: 구현(`applyFirmware(vm, firmware, osType)`). provisioner의 `diskAccessMode`는 CD-ROM DataVolume에도 적용. Step 4: `go test ./internal/kubevirt/` PASS. Commit "Build ISO install VMs and Windows/EFI devices".

### Task 3: API

**Files:** Modify `backend/internal/httpapi/router.go`(VM 만들기 요청 `boot`, 오류 대응, CD-ROM 빼기 경로, Provisioner 인터페이스 `EjectCDROM`), `backend/internal/store`의 Store 인터페이스 구현 연결. Test `backend/internal/httpapi/iso_test.go`.

- [ ] Step 1: 실패하는 시험 — `TestCreateISOVirtualMachine`(201, provisioner가 받은 plan.InstallISO), `TestCreateVirtualMachineISOErrors`(IMAGE_NOT_ISO 400), `TestEjectCDROMRefusedWhileRunning`(409 VM_RUNNING, provisioner 미호출), `TestEjectCDROM`(204, 저장소와 provisioner 둘 다), `TestEjectMissingCDROM`(404 CDROM_NOT_FOUND), 인덱스 `2`나 `x` → 400.
- [ ] Step 2–4: FAIL → 구현 → `go vet ./... && go test ./...` PASS. Commit "Create VMs from an install ISO and eject their CD-ROMs".

### Task 4: 화면

**Files:** Modify `frontend/src/api.ts`, `frontend/src/pages/VMCreate.tsx`, `frontend/src/pages/VMDetail.tsx`(볼륨 탭 CD-ROM 줄, 콘솔 기본 보기), `frontend/src/pages/VMs.tsx`(이미지 칸), `frontend/src/i18n.ts`, `docs/ui-glossary.md`.

- [ ] Step 1: 용어표: "설치 ISO로 운영체제를 설치함 | ISO에서 설치 | Install from ISO", "Windows 설치용 드라이버 ISO | 드라이버 ISO | Driver ISO", "가상 머신에서 CD-ROM을 뺌 | 빼기 | Eject".
- [ ] Step 2: VMCreate 이미지 묶음에 `Tabs` "디스크 이미지"/"ISO에서 설치"(캔버스). ISO 탭: 준비된 `format === "iso"` 이미지 타일, OS `Select`(Linux/Windows), Windows이면 드라이버 ISO `Select`("없음" + 설치 ISO를 뺀 ISO), 드라이버 없음일 때 경고 "드라이버 없이는 설치 화면에 디스크가 보이지 않습니다", Windows 경고 Alert "Windows 설치 ISO는 부팅할 때 키 입력을 기다립니다. 만든 뒤 바로 콘솔을 여세요". 접속 계정 묶음 숨김. 머신 타입의 "디스크 부족" 판정은 ISO에서 하지 않는다. 요약의 이미지 칸 라벨 "설치 ISO".
- [ ] Step 3: 목록·상세 이미지 칸: 이미지가 ISO면 "ISO 설치: <이름>".
- [ ] Step 4: 상세 볼륨 탭: `installIsoAttached`/`driverIsoImageId`인 CD-ROM 줄(이름, "CD-ROM", 이미지 이름)과 줄 끝 `빼기`(실행 중이면 꺼 두고 title "꺼진 뒤에 뺄 수 있습니다"), 확인 창.
- [ ] Step 5: 콘솔 탭 기본 보기: 이미지가 ISO인 가상 머신이면 "화면".
- [ ] Step 6: `npm run build` 성공. Commit "Install VMs from an ISO in the console".

### Task 5: 배포 안내와 e2e (클러스터 차례 때만 실행)

**Files:** Modify `README.md`(vmStateStorageClass), Create `frontend/e2e/iso.spec.ts`.

- [ ] Step 1: README: Windows·EFI 가상 머신은 KubeVirt CR `spec.configuration.vmStateStorageClass`(예 `kvirt`)가 있어야 만들어진다는 것과 patch 명령.
- [ ] Step 2: `iso.spec.ts` — Alpine virt ISO를 URL로 등록(형식 자동 "설치 ISO") → 준비 대기 → 만들기 화면 ISO 탭에서 고르고 small 머신 타입으로 만들기 → 실행 중 → 콘솔 기본이 화면이고 연결됨 → 중지 → 볼륨 탭에서 CD-ROM `빼기` → 줄이 사라짐 → 삭제 후 `<vm>-cdrom-0` DataVolume이 없는지는 API의 VM 목록에서 사라진 것과 수동 kubectl로 본다. 정리: VM, ISO 이미지.
- [ ] Step 3: 실행: CI 세션이 준 차례에 `npx playwright test iso`. Commit "Test ISO installs end to end".

# 이미지 2: 파일 업로드와 설치 ISO 형식 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 이미지 파일(qcow2, raw, ISO)을 브라우저에서 올려 이미지로 등록하고, URL·업로드 이미지에 형식(디스크/설치 ISO)을 둔다.

**Architecture:** 등록 요청(`source: "upload"`)이 이미지를 `Uploading`으로 저장하고, 이미지 캐시 재조정기가 `source.upload` DataVolume을 만든다. 브라우저는 파일 본문을 `PUT …/images/{id}/upload`로 보내고, API는 `UploadTokenRequest`로 토큰을 받아 `cdi-uploadproxy`로 흘려 보내며 보낸 바이트로 진행률을 기록한다. 흘려 보내는 요청은 프로세스 안의 표에 있고, 표에 없는 `Uploading` 이미지는 재조정기가 실패로 둔다.

**Tech Stack:** Go(chi, pgx v5, client-go dynamic), CDI v1.66.1, React/Vite/TS(react-query, `frontend/src/ui`), nginx, Playwright.

**Spec:** `docs/superpowers/specs/2026-12-24-images-design.md` 6.1, 6.2, 6.3, 6.8절. ISO 설치 가상 머신(6.5), Windows 구성(6.6), 화면 콘솔(6.7)은 계획 3·4. 펌웨어 고르기(6.1 `firmware`)는 Windows 구성과 함께 계획 4에서 한다. 지금 `efi`를 고르게 하면 가상 머신이 BIOS로 떠서 부팅하지 못한다.

## Global Constraints

- 화면 문구는 입력 형식, 못 하는 이유, 위험 경고만(`/Users/nathan/workspace/my_app/kloudia/DESIGN.md`, 저장소 밖, 커밋 금지). 화면 부품은 `frontend/src/ui`만.
- 용어는 `docs/ui-glossary.md`. 새 용어("파일 업로드", "설치 ISO", "업로드 중")는 그 표에 더한다.
- 새 DB 열을 만들지 않는다(계획 1이 다 만들었다). 새 값 `source_kind = 'upload'`, `status = 'Uploading'`, `format = 'iso'`은 옛 버전이 잘못 다루므로 `deploy/rollback-checks/images-sources.sql`이 이미 잡는다(`source_kind <> 'url' OR format <> 'disk'`). `status = 'Uploading'`인 URL 행은 생기지 않는다.
- 업로드 크기 상한 설정 `FJORD_IMAGE_UPLOAD_MAX_BYTES`, 기본 1 TiB(1099511627776).
- 업로드 프록시 주소 설정 `FJORD_CDI_UPLOAD_PROXY_URL`, 기본 `https://cdi-uploadproxy.cdi.svc`. 인증서는 ConfigMap `cdi/cdi-uploadproxy-signer-bundle`의 `ca-bundle.crt`로 확인한다(CDI@c8129be0 `pkg/operator/resources/cert/factory.go:172-185`, `pkg/operator/controller/route.go:176-180`). Harvester처럼 검증을 끄지 않는다(harvester@939ee7e8 `pkg/image/cdi/upload.go:54-57`은 InsecureSkipVerify).
- 커밋 메시지 끝: `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.
- 저장소 시험: `export FJORD_STORE_TEST_DATABASE_URL='postgres://postgres:pw@127.0.0.1:55439/kloudia?sslmode=disable'`.
- 140.99: try 차례는 CI 세션이 정한다. VM은 small, 클러스터 전체 동시 2대, 이미지 복사는 한 번에 하나. main 머지는 CI 세션이 한다.
- 보안 세션의 `fix/image-url-private-addresses`(3cd02f3)가 `image_routes.go`의 URL 검사와 `i18n.ts`를 고친다. 먼저 main에 들어가면 합치고, 아니면 겹치는 줄을 그 세션에 알린다.

## Review Focus

1. 업로드 도중 브라우저가 끊김 → 이미지 `Failed`("업로드가 끊겼습니다"), 캐시 DataVolume 삭제. "준비됨"이 되면 안 된다. (Task 3 시험)
2. 등록만 하고 본문을 보내지 않은 이미지, 또는 API 재시작으로 끊긴 업로드 → 영원히 `Uploading`으로 남지 않는다. (Task 2 시험)
3. 같은 이미지에 PUT 두 번 동시 → 두 번째는 `409 IMAGE_UPLOAD_BUSY`. 끝난 이미지에 PUT → `409 IMAGE_NOT_UPLOADING`. (Task 3 시험)
4. 본문 앞 32바이트가 등록 때의 `header`와 다름(다른 파일을 고름) → 끊고 실패. (Task 3 시험)
5. 설치 ISO 이미지로 디스크 가상 머신 만들기 → `400 IMAGE_IS_ISO`. 화면의 이미지 고르기에도 보이지 않는다. (Task 1, 5 시험)

---

### Task 1: 형식과 업로드 이미지 저장

**Files:**
- Modify: `backend/internal/store/image.go`, `backend/internal/store/postgres.go`(CreateVirtualMachine), `backend/internal/domain/domain.go`
- Test: `backend/internal/store/image_test.go`

**Interfaces:**
- Produces: `domain.ImageSourceUpload = "upload"`; `domain.CreateUploadImageInput{Name, OSType, Format, FileName string; VirtualSizeBytes int64}`;
  `(*Postgres) CreateUploadImage(ctx, projectID *string, input) (domain.Image, error)` (nil이면 공개 이미지);
  `(*Postgres) FinishImageUpload(ctx, imageID string) (bool, error)` (Uploading→Importing, progress NULL);
  `(*Postgres) FailImageUpload(ctx, imageID, message string) (bool, error)` (Uploading에서만, cache_status Failed);
  `store.ErrImageIsISO`.

- [ ] 시험 먼저: `TestCreateUploadImageIsUploading`(status Uploading, cache Pending, cache_volume, source_kind upload, source_name = 파일 이름, source_url 빈값, virtual/min root disk = 크기, format 그대로), `TestFinishAndFailImageUpload`(Uploading에서만 바뀜, 두 번째 호출 false), `TestVMFromISOImageIsRefused`(`CreateVirtualMachine`이 format iso 이미지에 `ErrImageIsISO`), `TestCreateImageKeepsFormat`(URL 이미지 format iso 저장).
- [ ] 실행 → 컴파일 실패 확인. 구현. `ListImagesWithCache`는 그대로 업로드 이미지를 포함한다(크기가 있고 cache Pending).
- [ ] `go test ./internal/store/` 통과 → 커밋.

### Task 2: 캐시 재조정기의 업로드 원본

**Files:**
- Modify: `backend/internal/kubevirt/image_cache.go`
- Test: `backend/internal/kubevirt/image_cache_test.go`

**Interfaces:**
- Consumes: Task 1의 `FailImageUpload`.
- Produces: `kubevirt.UploadActivity` 인터페이스 `Active(imageID string) bool`; `NewImageCache(..., snapshots, uploads UploadActivity, started time.Time)`;
  `ImageCacheStore`에 `FailImageUpload` 추가; 메시지 상수 `imageUploadBroken = "업로드가 끊겼습니다"`.

- [ ] 시험 먼저:
  - `TestUploadImageCacheIsAnUploadDataVolume`: `spec.source == {"upload": {}}`, 주석 `upload:<id>`.
  - `TestUploadingImageKeepsItsUploadProgress`: status Uploading, DV phase UploadReady → `SetImageProgress`를 부르지 않는다.
  - `TestIdleUploadFails`: Uploading, 활동 없음, `CreatedAt`이 `started`보다 앞(재시작) 또는 10분 넘음 → `FailImageUpload("업로드가 끊겼습니다")`, DataVolume 삭제. 10분 안이고 재시작 뒤면 그대로.
  - `TestActiveUploadIsLeftAlone`: 활동 중이면 그대로.
  - `TestLostUploadImageCacheFails`: Ready 업로드 이미지의 캐시 PVC가 사라짐 → `Failed`(`imageDataLost`).
- [ ] 실행 → 실패 확인. 구현: `imageCacheSource`/`imageSourceKey`에 upload; Uploading 이미지는 진행률·`importFailure`를 건너뛴다(업로드 전 DataVolume은 CDI 이벤트가 없다); 잃은 캐시 처리에서 upload도 다시 채울 원본이 없다.
- [ ] `go test ./internal/kubevirt/` 통과 → 커밋.

### Task 3: 업로드 API와 CDI 업로드 프록시

**Files:**
- Create: `backend/internal/kubevirt/upload.go`, `backend/internal/httpapi/image_upload.go`, `backend/internal/imageprobe/header.go`
- Modify: `backend/internal/httpapi/image_routes.go`, `router.go`, `backend/internal/config/config.go`, `backend/cmd/api/main.go`, `deploy/dev/fjord.yaml`(RBAC)
- Test: `backend/internal/imageprobe/header_test.go`, `backend/internal/httpapi/image_upload_test.go`, `backend/internal/kubevirt/upload_test.go`

**Interfaces:**
- Produces: `imageprobe.ReadHeader(header []byte, fileBytes int64) (virtualSize int64, err error)` — qcow2면 헤더의 가상 크기, gzip(`1f8b`)/xz(`fd377a585a00`)/zstd(`28b52ffd`)/bzip2(`BZh`)/vmdk(`KDMV`)/vhdx(`vhdxfile`)/vhd(`conectix`)면 `ErrUploadFormat`, 나머지는 `fileBytes`. `VirtualSize`도 이 해석을 쓴다.
- Produces: `kubevirt.Uploader` — `WaitUploadReady(ctx, dvName) error`(최대 60초), `Send(ctx, dvName string, body io.Reader) error`(토큰을 받아 `POST {proxy}/v1beta1/upload`, `Content-Type: application/octet-stream`).
- Produces: `httpapi.uploadTable`(mutex 지도, `Begin(id) bool`, `End(id)`, `Active(id) bool`, `Sent(id) int64`) — `kubevirt.UploadActivity`를 만족한다.

- [ ] 시험 먼저:
  - `TestReadHeader`: qcow2 32바이트 → 가상 크기; ISO·raw → fileBytes; gzip/xz/vmdk/vhdx → `ErrUploadFormat`.
  - `TestCreateUploadImage`(httpapi): `{"source":"upload","fileName","fileBytes","header","format"}` → 201, Uploading. 상한 초과 → `413 IMAGE_TOO_LARGE`. 형식 거절 → `400 IMAGE_FORMAT_UNSUPPORTED`. header가 base64 32바이트가 아니면 400.
  - `TestUploadStreamsTheBody`: 가짜 `Uploader`에 본문이 그대로 간다; 끝나면 `FinishImageUpload`; 보낸 바이트로 진행률(정수 %)을 기록한다(2초에 한 번 이하).
  - `TestUploadRefusesASecondStream`: 표에 이미 있으면 `409 IMAGE_UPLOAD_BUSY`; status가 Uploading이 아니면 `409 IMAGE_NOT_UPLOADING`.
  - `TestUploadHeaderMismatchFails`: 앞 32바이트가 다르면 `Send` 전에 끊고 `FailImageUpload`, 400 `IMAGE_UPLOAD_MISMATCH`.
  - `TestBrokenUploadFails`: 본문 읽기 오류 또는 `Send` 오류 → `FailImageUpload("업로드가 끊겼습니다")`, 캐시 삭제.
  - `TestUploaderSendsWithToken`(kubevirt): 가짜 dynamic 클라이언트의 `uploadtokenrequests` 생성 응답의 `status.token`이 `Authorization: Bearer`로 `httptest` TLS 서버에 간다.
- [ ] 실행 → 실패 확인. 구현:
  - 라우트: `PUT /api/v1/projects/{projectID}/images/{imageID}/upload`, `PUT /api/v1/admin/images/{imageID}/upload`. 이미지가 그 범위에 있어야 한다(아니면 404).
  - 실패 처리와 정리는 `context.WithoutCancel(r.Context())`로 한다(요청이 끊겨도 기록되게).
  - RBAC: ClusterRole에 `upload.cdi.kubevirt.io` `uploadtokenrequests` `create`. Role(네임스페이스 `cdi`)에 ConfigMap `cdi-uploadproxy-signer-bundle` `get`(resourceNames).
  - 설정: `FJORD_IMAGE_UPLOAD_MAX_BYTES`, `FJORD_CDI_UPLOAD_PROXY_URL`. `README.md`의 설정 표에 더한다.
- [ ] `go test ./...` 통과 → 커밋.

### Task 4: URL 이미지의 형식과 크기

**Files:**
- Modify: `backend/internal/imageprobe/imageprobe.go`, `backend/internal/httpapi/image_routes.go`
- Test: `backend/internal/imageprobe/imageprobe_test.go`, `backend/internal/httpapi/image_test.go`

- [ ] 시험 먼저: `TestVirtualSizeFallsBackToContentLength`(qcow2가 아니고 압축도 아니면 `Content-Range`의 전체 크기 또는 `Content-Length`); 압축 URL은 지금처럼 크기 모름. `TestCreateURLImageWithFormat`: `format: "iso"`가 저장된다, 잘못된 값은 `400 IMAGE_FORMAT_INVALID`.
- [ ] 구현 → `go test ./...` 통과 → 커밋.

### Task 5: 화면

**Files:**
- Create: `frontend/src/uploads.ts`(전역 업로드 상태: XHR, 진행률 구독)
- Modify: `frontend/src/api.ts`, `frontend/src/i18n.ts`, `frontend/src/pages/imageParts.tsx`, `frontend/src/pages/Images.tsx`, `frontend/src/pages/admin/PublicImages.tsx`, `frontend/src/pages/VMCreate.tsx`, `frontend/nginx.conf`, `docs/ui-glossary.md`

- [ ] 등록 창: `Segmented` `URL` / `파일 업로드`. 업로드는 파일 고르기(형식 안내 "qcow2, raw, iso"), 형식 select(디스크/설치 ISO, 이름이 `.iso`로 끝나면 설치 ISO 기본), OS. URL에도 형식 select(경로가 `.iso`로 끝나면 기본 설치 ISO). 예시 이미지에 virtio-win(stable 주소, 설치 ISO, Windows)을 더한다.
- [ ] 업로드 흐름: 등록 → 창 닫기 → `uploads.ts`가 `File.slice(0, 32)`를 먼저 등록 요청에 담고, 응답의 ID로 XHR `PUT`. 화면 부품 밖이라 다른 화면으로 가도 이어진다. 진행 중이면 목록 위 `Alert`(warning) "업로드가 끝날 때까지 이 탭을 닫지 마세요", `beforeunload` 경고.
- [ ] 목록 상태: Uploading → "업로드 중 N%"(서버 progress). 원본 열: 업로드면 "파일" + 파일 이름.
- [ ] 가상 머신 만들기: `format === "iso"` 이미지는 고르기에서 뺀다.
- [ ] nginx: `location ~ ^/api/v1/(projects/[^/]+|admin)/images/[^/]+/upload$ { client_max_body_size 0; proxy_request_buffering off; proxy_read_timeout 24h; proxy_send_timeout 24h; proxy_pass …; proxy_set_header Host $http_host; }`.
- [ ] i18n(ko/en): 새 오류 코드(`IMAGE_TOO_LARGE`, `IMAGE_FORMAT_UNSUPPORTED`, `IMAGE_UPLOAD_BUSY`, `IMAGE_NOT_UPLOADING`, `IMAGE_UPLOAD_MISMATCH`, `IMAGE_IS_ISO`, `IMAGE_FORMAT_INVALID`)와 문구.
- [ ] `npm run build` 통과 → 커밋.

### Task 6: 140.99 시험

**Files:**
- Create: `frontend/e2e/image-upload.spec.ts`

- [ ] 시험: CirrOS qcow2를 시험 시작 때 내려받아(`platform-cirros`의 원본 URL) 등록 창의 파일 업로드로 올린다 → 목록에 "업로드 중"이 보였다가 Ready(최대 10분) → 그 이미지로 small 가상 머신 → 부팅 로그 "login:". 다른 이미지로 업로드하다 페이지를 닫는 경우는 API로: 등록 후 본문 절반만 보내고 끊기 → `Failed`. afterAll이 가상 머신, 이미지를 지운다.
- [ ] CI 세션이 정한 차례에 main 합치기 → 푸시 → CI → `kvirt.sh try` → 이 시험 → 업로드 파드가 NetworkPolicy `image-import`에 걸리지 않는지 확인(보안 세션 요청) → 결과를 CI 세션에 알림.

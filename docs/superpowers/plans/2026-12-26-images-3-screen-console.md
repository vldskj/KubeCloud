# 화면 콘솔(VNC) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 가상 머신 상세 콘솔 탭에서 가상 머신의 그래픽 화면을 보고 키보드·마우스로 조작한다(ISO 설치의 전제).

**Architecture:** API가 KubeVirt `virtualmachineinstances/vnc` 하위 리소스 웹소켓을 시리얼 콘솔과 같은 방식으로 중계한다(`kubevirt/console_streamer.go`의 dial·proxy를 하위 리소스 이름만 바꿔 쓴다). 브라우저는 noVNC `RFB`로 그 웹소켓에 붙는다. 시리얼과 화면의 세션 표는 따로다.

**Tech Stack:** Go(chi, gorilla/websocket, client-go), React/Vite/TS, `@novnc/novnc` 1.7.0.

**Spec:** `docs/superpowers/specs/2026-12-24-images-design.md` §6.7 (화면 콘솔)

## Global Constraints

- 경로: `GET /api/v1/projects/{projectID}/vms/{vmID}/vnc` (웹소켓). 시리얼 stream처럼 `ownPages`를 건다.
- 하위 리소스: `apis/subresources.kubevirt.io/v1/namespaces/{ns}/virtualmachineinstances/{vm}/vnc`, 웹소켓 하위 프로토콜은 시리얼과 같은 `binary.k8s.io`. `preserveSession`은 보내지 않는다(기본 false: 새 연결이 기존 세션을 끊는다 — kubevirt@v1.9.1 `pkg/virt-api/rest/vnc.go:43-53`).
- 다른 세션이 화면을 가져가면 브라우저 쪽을 `ConsoleReplacedCloseCode`(4001)로 닫는다(시리얼과 같음).
- noVNC: `@novnc/novnc` 1.7.0, MPL-2.0(패키지 `LICENSE.txt`). 고치지 않고 의존성으로 쓴다. 빌드 결과에 고지 파일 `third-party-notices.txt`를 둔다(MPL-2.0 §3.2: 실행형 배포 시 원본 위치 고지).
- 화면 부품은 `frontend/src/ui`만 쓴다. noVNC는 화면 표시 위젯으로만 쓴다(스펙 §6.7).
- 문구: 입력 형식, 못 하는 이유, 위험 경고만(DESIGN.md). 용어는 `docs/ui-glossary.md`에 먼저 추가한다: 화면 콘솔 = "화면"(Screen).
- 탭 기본: 지금은 "화면"이 아니라 "시리얼"이다. ISO로 만든 가상 머신의 기본을 "화면"으로 하는 것은 ISO 계획(계획 4)에서 한다.

## Review Focus

1. 가상 머신이 꺼져 있거나 시작 중일 때 화면을 열면 409 `VM_CONSOLE_UNAVAILABLE`, 화면에는 "실행 중일 때만" 이유가 보인다. (Task 1 시험)
2. 두 번째 브라우저가 화면을 열면 첫 번째는 "다른 곳에서 열었다"로 끝나고 다시 연결할 수 있다. 시리얼 세션은 영향받지 않는다. (Task 1 시험: 세션 표 분리)
3. 화면 탭을 떠나거나 다른 탭으로 바꾸면 웹소켓이 닫힌다(백엔드 연결·KubeVirt 세션이 남지 않는다). (Task 2: 언마운트 시 `rfb.disconnect()`)
4. 키보드 포커스: 화면을 클릭하면 키 입력이 가상 머신으로 가고, 페이지의 단축키(브라우저 기본 Tab 이동 등)와 섞이지 않는다. Ctrl+Alt+Del은 버튼으로만 보낸다. (Task 3 e2e)
5. 화면 크기: 가상 머신 해상도가 카드보다 크면 축소해서 보인다(`scaleViewport = true`), 가로 스크롤이 생기지 않는다. (Task 3 e2e 스크린숏)

---

### Task 1: API가 화면 웹소켓을 중계한다

**Files:**
- Modify: `backend/internal/kubevirt/console_streamer.go`
- Modify: `backend/internal/httpapi/router.go` (ConsoleStreamer 인터페이스, noop, `/console` 상태, 새 `/vnc` 경로)
- Test: `backend/internal/kubevirt/console_streamer_test.go`, `backend/internal/httpapi/console_test.go`(있으면 그 파일, 없으면 새로)

**Interfaces:**
- Produces:
  - `func (s *ConsoleStreamer) StreamVirtualMachineScreen(w http.ResponseWriter, r *http.Request, vm domain.VirtualMachine) error`
  - `func (s *ConsoleStreamer) ScreenInUse(vmID string) bool`
  - `consoleWebSocketURL(host, namespace, vmID, subresource string) (string, error)` — `subresource`는 `"console"` 또는 `"vnc"`.
  - httpapi `ConsoleStreamer` 인터페이스에 위 두 메서드. `noopConsoleStreamer`도 구현.
  - `GET .../console` 응답 `data`에 `"screenInUse": bool` 추가.
  - `GET .../vnc`: 실행 중이 아니면 409 `VM_CONSOLE_UNAVAILABLE`, 중계 실패면 502 `VM_CONSOLE_STREAM_FAILED`.

- [ ] **Step 1: 실패하는 시험**
  - `TestConsoleWebSocketURLForScreen`: `consoleWebSocketURL("https://10.0.0.1:6443", "fjord-vms", "platform-a", "vnc")` == `"wss://10.0.0.1:6443/apis/subresources.kubevirt.io/v1/namespaces/fjord-vms/virtualmachineinstances/platform-a/vnc"`.
  - `TestScreenAndSerialSessionsAreSeparate`: `s.screens.begin("a")` 뒤 `s.ConsoleInUse("a") == false`, `s.ScreenInUse("a") == true`.
  - httpapi `TestScreenRefusedWhileStopped`: 상태 리더가 `RuntimeStatus: "Stopped"` → `GET /vnc` 409, 코드 `VM_CONSOLE_UNAVAILABLE`, 스트리머 미호출.
  - httpapi `TestScreenStreams`: Running → 기록용 스트리머의 `StreamVirtualMachineScreen`이 그 VM으로 한 번 불린다.
  - httpapi `TestConsoleStatusReportsScreenInUse`: 스트리머 `ScreenInUse` true → `data.screenInUse == true`.
- [ ] **Step 2:** `cd backend && go test ./internal/kubevirt/ ./internal/httpapi/ -run 'Screen|ConsoleWebSocketURL'` → 컴파일 실패 또는 FAIL.
- [ ] **Step 3: 구현.** `ConsoleStreamer`에 `screens consoleSessions`를 더하고, 기존 `StreamVirtualMachineConsole`의 본문을 `stream(w, r, vm, subresource, sessions *consoleSessions)`로 빼서 둘이 같이 쓴다. `dial`은 `subresource`를 받는다. `/vnc` 경로는 `/console/stream` 핸들러와 같은 검사를 쓰고, 두 핸들러의 공통 부분(VM 읽기, 실행 검사)은 한 함수로 묶는다.
- [ ] **Step 4:** 같은 명령 → PASS. 전체 `go vet ./... && go test ./...` → PASS.
- [ ] **Step 5: Commit** — "Relay a VM's screen (VNC) like its serial console".

### Task 2: 콘솔 탭의 "화면"

**Files:**
- Modify: `frontend/package.json` (`@novnc/novnc` `1.7.0` 정확히 고정)
- Create: `frontend/src/novnc.d.ts` (`declare module "@novnc/novnc"` — `RFB` 기본 내보내기: 생성자 `(target: HTMLElement, url: string, options?: { wsProtocols?: string[] })`, `scaleViewport`, `resizeSession`, `focusOnClick`, `disconnect()`, `sendCtrlAltDel()`, 이벤트 `connect`/`disconnect`(`detail.clean`)
- Create: `frontend/src/pages/VMScreen.tsx` (`ScreenConsole({ projectId, vmId, running, standalone? })`)
- Modify: `frontend/src/pages/VMDetail.tsx` (콘솔 탭 위에 `Segmented` "화면" / "시리얼", 기본 "시리얼")
- Modify: `frontend/src/api.ts` (`screenStreamURL(projectId, vmId)`, `ConsoleStatus.screenInUse`)
- Modify: `frontend/src/i18n.ts`, `docs/ui-glossary.md`
- Create: `frontend/public/third-party-notices.txt`

**Interfaces:**
- Consumes: Task 1의 `GET .../vnc`, `screenInUse`, 닫힘 코드 4001(`CONSOLE_REPLACED_CLOSE_CODE`).
- Produces: `ScreenConsole` (계획 4가 ISO 가상 머신의 기본 탭으로 쓴다), 상세의 콘솔 보기 상태 `consoleView: "screen" | "serial"`.

- [ ] **Step 1:** 용어표에 행 추가: "가상 머신의 그래픽 화면을 보고 조작함 | 화면 | Screen | VNC, 그래픽 콘솔", "화면에 Ctrl+Alt+Del을 보냄 | Ctrl+Alt+Del 보내기 | Send Ctrl+Alt+Del | -".
- [ ] **Step 2:** `npm install --save-exact @novnc/novnc@1.7.0`, 고지 파일(noVNC 1.7.0, MPL-2.0, 원본 https://github.com/novnc/noVNC/tree/v1.7.0, 포함 파일 `core/`, `vendor/pako`(MIT)).
- [ ] **Step 3:** `ScreenConsole` 구현. 상태는 시리얼과 같은 이름(`checking | busy | connecting | connected | closed | replaced | unavailable`). `useQuery`로 `/console` 상태를 읽어 `screenInUse`면 `busy`(시리얼의 "다른 곳에서 쓰는 중"과 같은 확인 버튼). 연결: `new RFB(host, screenStreamURL(...))`, `scaleViewport = true`, `resizeSession = false`, `focusOnClick = true`. `disconnect` 이벤트에서 닫힘 코드를 볼 수 없으므로, 4001 판단은 `screenInUse`를 다시 읽어 true면 `replaced`로 한다. 언마운트·`running`이 false가 될 때 `rfb.disconnect()`. 머리글 버튼: 연결/끊기, "Ctrl+Alt+Del 보내기"(연결됐을 때만), 새 창(시리얼의 새 창처럼 `?view=screen`).
- [ ] **Step 4:** VMDetail 콘솔 탭: `Segmented`로 화면/시리얼. 부팅 로그는 시리얼 보기에만 둔다. `ConsoleWindow`는 `view=screen`이면 `ScreenConsole`.
- [ ] **Step 5:** i18n 키(ko/en): `consoleViewScreen` "화면"/"Screen", `consoleViewSerial` "시리얼"/"Serial", `screenCtrlAltDel` "Ctrl+Alt+Del 보내기"/"Send Ctrl+Alt+Del". 나머지 상태 문구는 시리얼 것을 다시 쓴다.
- [ ] **Step 6:** `npm run build` → 성공(타입 오류 없음). 번들에 noVNC가 들어가고 `dist/third-party-notices.txt`가 있다.
- [ ] **Step 7: Commit** — "Show a VM's screen in the console tab".

### Task 3: e2e (클러스터 차례 때만)

**Files:**
- Create: `frontend/e2e/screen.spec.ts`

- [ ] **Step 1:** 시험 `show a running VM's screen and send Ctrl+Alt+Del`: CirrOS 가상 머신을 API로 만들고 Running을 기다린 뒤 콘솔 탭 → "화면" → 연결. 기대: canvas가 보이고 크기 > 0, 상태 배지 "연결됨", 페이지에 가로 스크롤 없음(`document.documentElement.scrollWidth <= clientWidth`), "Ctrl+Alt+Del 보내기"가 켜져 있고 누르면 오류가 없다. 두 번째 페이지에서 같은 화면을 열면 첫 페이지가 `replaced` 문구를 보인다. 시리얼 보기로 바꾸면 화면 웹소켓이 닫힌다(`/console`의 `screenInUse`가 false가 된다).
- [ ] **Step 2:** 실행은 CI 세션이 준 차례에만: `(cd frontend && ../scripts/kvirt-e2e.py npx playwright test screen)` (로그인이 main에 들어간 뒤) 또는 `FJORD_UI_URL=http://192.168.140.99 npx playwright test screen`.
- [ ] **Step 3: Commit** — "Test the screen console end to end".

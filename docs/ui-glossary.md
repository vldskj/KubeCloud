# Fjord Cloud 용어표

화면 문구(`frontend/src/i18n.ts`), 디자인 캔버스, 문서는 이 표를 따른다. 표에 없는 새 개념을 화면에 올릴 때는 먼저 이 표에 추가한다.

## 원칙

- 가상화 대상은 **가상 머신**이라고 부른다. "인스턴스"는 쓰지 않는다. KubeVirt 리소스 이름(VirtualMachine)과 백엔드 도메인 이름이 같다.
- 가상 머신의 vCPU·메모리·루트 디스크 조합은 **머신 타입**이다. "사양", "플레이버", "인스턴스 타입"은 쓰지 않는다.
- 띄어쓰기: 두 단어로 된 용어는 띄어 쓴다(가상 머신, 머신 타입, 보안 그룹, 키 페어, 루트 디스크). 약어가 붙은 용어는 약어를 그대로 둔다(VPC, 플로팅 IP).
- 영어 화면은 문장 첫 글자만 대문자로 쓴다(Virtual machines, Machine types).
- 코드 식별자·API 경로도 화면 용어에 맞춘다. `flavor` 는 `machineType` 으로 바꾼다. 화면 디자인을 먼저 정하고 API 는 그 뒤에 맞춘다.

## 용어

| 개념 | 한국어 | 영어 | 쓰지 않는 말 |
|---|---|---|---|
| 가상 머신 | 가상 머신 | Virtual machine | 가상머신, 인스턴스, VM(화면 본문) |
| 정해 둔 vCPU·메모리·디스크 조합 | 머신 타입 | Machine type | 사양, 플레이버, 인스턴스 타입, 사이즈 |
| 사용자가 직접 정한 vCPU·메모리 | 직접 입력 | Custom | 커스텀 사양 |
| 가상 머신 부팅 디스크 | 루트 디스크 | Root disk | 부트 디스크 |
| 추가로 붙이는 디스크 | 볼륨 | Volume | 블록 스토리지, 데이터 디스크 |
| 볼륨을 가상 머신에 연결 / 해제 | 붙이기 / 떼기 | Attach / Detach | 연결, 해제, 마운트 |
| 볼륨 상태 | 만드는 중, 사용 가능, 붙이는 중, 사용 중, 떼는 중, 오류, 클러스터에 없음 | Creating, Available, Attaching, In use, Detaching, Error, Not in cluster | |
| 게스트 안에서 볼륨이 보이는 경로 | 장치 경로 | Device path | 디바이스명 |
| 볼륨이나 가상 머신 루트 디스크를 한 시점 그대로 복사해 둔 것 | 스냅샷 | Snapshot | 백업, 사본, 이미지 |
| 스냅샷을 만드는 동작 | 스냅샷 뜨기 | Take snapshot | 스냅샷 생성, 찍기 |
| 스냅샷 상태 | 만드는 중, 사용 가능, 오류, 클러스터에 없음 | Creating, Ready, Error, Not in cluster | |
| 스냅샷이 실제로 차지하는 공간(압축) | 저장 크기 | Stored size | 사용량, 실제 크기 |
| 스냅샷으로 새 볼륨을 만듦 | 이 스냅샷으로 볼륨 만들기 | Create volume from snapshot | 복원, 롤백 |
| 볼륨을 스냅샷 시점으로 되돌림 | 스냅샷으로 되돌리기 | Revert to snapshot | 복원, 롤백, 원복 |
| 되돌리는 동안의 볼륨 상태 | 되돌리는 중 | Reverting | |
| 가상 머신 루트 디스크의 스냅샷 | 루트 디스크 스냅샷 | Root disk snapshot | VM 스냅샷, 시스템 스냅샷 |
| 스냅샷 목록에서 스냅샷을 뜬 대상 | 원본 | Source | 원래 볼륨 |
| 되돌리는 동안의 가상 머신 상태 | 되돌리는 중 | Reverting | |
| 디스크 이미지 | 이미지 | Image | 템플릿 |
| 모든 프로젝트가 쓰는 이미지 | 공용 이미지 | Public image | 퍼블릭 이미지 |
| 한 프로젝트만 쓰는 이미지 | 프로젝트 이미지 | Project image | 개인 이미지 |
| 가상 머신이나 루트 디스크 스냅샷으로 이미지를 만듦 | 이미지로 만들기 | Make image | 템플릿화, 캡처, 이미지 생성 |
| 이미지를 어디서 가져왔는지(URL, 파일, 스냅샷) | 원본 | Source | 소스, 출처 |
| 이미지가 디스크인지 설치용 ISO인지 | 형식 (디스크, 설치 ISO) | Format (Disk, Install ISO) | 타입, 포맷 |
| 이미지가 클러스터에 들어와 가상 머신을 만들 수 있는지 | 클러스터 준비 | In cluster | 캐시 상태 |
| 브라우저에서 이미지 파일을 올려 이미지로 등록함 | 파일 업로드 | File upload | 파일 등록, 임포트 |
| 파일을 올리는 동안의 이미지 상태 | 업로드 중 | Uploading | 전송 중 |
| 격리된 사설 네트워크 | VPC | VPC | 가상 네트워크 |
| VPC 안의 주소 범위 | 서브넷 | Subnet | |
| NAT 로 외부에 나갈 수 있는 서브넷 | 퍼블릭 서브넷 | Public subnet | 공개 서브넷 |
| VPC 안에서만 통신하는 서브넷 | 프라이빗 서브넷 | Private subnet | 비공개 서브넷 |
| VPC 안에서 가상 머신을 찾는 이름(`web-01.vpc.internal`) | 내부 도메인 이름 | Internal domain name | 호스트명, 프라이빗 DNS |
| 퍼블릭 서브넷의 외부 출구 | NAT 게이트웨이 | NAT gateway | |
| VPC 를 고르지 않았을 때 붙는 네트워크 | 기본 파드 네트워크 | Default pod network | Pod 네트워크 |
| 방화벽 규칙 묶음 | 보안 그룹 | Security group | 보안그룹 |
| 외부에서 들어오는 공인 주소 | 플로팅 IP | Floating IP | 공인 IP, EIP |
| 로그인용 SSH 키 (예정) | 키 페어 | Key pair | 키페어 |
| 들어온 연결을 여러 가상 머신이나 컨테이너에 나누는 것 | 로드 밸런서 | Load balancer | 로드밸런서 |
| 로드 밸런서가 연결을 받는 포트와 그 설정 | 리스너 | Listener | 수신기, 프런트엔드 |
| 리스너가 연결을 보내는 가상 머신이나 컨테이너 | 대상 | Target | 타깃, 멤버, 백엔드 |
| 대상이 연결을 받는 포트 | 대상 포트 | Target port | 백엔드 포트 |
| 연결을 대상에 나누는 방법 | 분산 방식: 라운드 로빈, 최소 연결, 소스 IP | Algorithm: Round robin, Least connections, Source IP | 알고리즘(화면) |
| 리스너에 접속할 수 있는 주소 범위 | 허용 대역 | Allowed CIDRs | 화이트리스트 |
| 대상 상태 | 정상, 비정상, 확인 전 | Healthy, Unhealthy, Not checked | |
| 로드 밸런서 상태 | 만드는 중, 사용 가능, 삭제 중 | Creating, Available, Deleting | |
| 이미지 하나를 가상 머신 없이 실행하는 것 | 컨테이너 | Container | 파드, Pod, 인스턴스 |
| 컨테이너가 받아 쓰는 이미지의 위치 | 이미지 주소 | Image address | 이미지 URL, 레지스트리 경로 |
| 컨테이너의 vCPU·메모리 조합 | 크기 | Size | 머신 타입, 사양 |
| 끝난 컨테이너를 다시 실행할지 정하는 것 | 재시작 정책: 항상, 실패 시, 안 함 | Restart policy: Always, On failure, Never | |
| 이미지의 기본 명령 대신 실행할 것 | 실행 명령 | Command | 엔트리포인트, 인자 |
| 컨테이너에 넘기는 이름과 값 | 환경 변수 | Environment variable | |
| 컨테이너의 프로그램이 출력한 것 | 로그 | Logs | 콘솔 로그 |
| 컨테이너 안의 셸 | 콘솔 | Console | 터미널, exec |
| 컨테이너 상태 | 만드는 중, 실행 중, 다시 시작하는 중, 종료됨, 중지하는 중, 중지됨, 오류, 삭제 중 | Creating, Running, Restarting, Exited, Stopping, Stopped, Error, Deleting | |
| 시작·중지·다시 시작 | 시작, 중지, 다시 시작 | Start, Stop, Restart | 재시작, 재부팅 |
| 시리얼 콘솔 접속 | 콘솔 연결 | Connect console | 콘솔 열기 |
| 가상 머신의 그래픽 화면을 보고 조작함 | 화면 | Screen | VNC, 그래픽 콘솔 |
| 화면에 Ctrl+Alt+Del을 보냄 | Ctrl+Alt+Del 보내기 | Send Ctrl+Alt+Del | - |
| 설치 ISO로 빈 디스크에 운영체제를 설치함 | ISO에서 설치 | Install from ISO | ISO 부팅 |
| Windows 설치에 쓰는 virtio 드라이버 ISO | 드라이버 ISO | Driver ISO | virtio-win(화면 라벨) |
| 가상 머신의 CD-ROM에서 ISO를 꺼냄 | 빼기 | Eject | 분리, 떼기(볼륨에만 씀) |
| 첫 부팅 때 만드는 로그인 계정 | 접속 계정 (cloud-init) | Login account (cloud-init) | 유저 데이터, 초기 설정 |
| 시리얼 출력 기록 | 부팅 로그 | Boot log | 콘솔 로그 |
| 관리자 전용 화면 묶음 | 관리자 모드 | Admin mode | 관리, 어드민 |
| 콘솔에 로그인하는 사람 | 사용자 | User | 계정, 회원, 유저 |
| 모든 프로젝트와 관리자 모드를 쓰는 역할 | 관리자 | Admin | 어드민, 운영자 |
| 프로젝트에 속한 사용자 | 멤버 | Member | 구성원, 참여자 |
| 관리자가 전달하고 첫 로그인 때 바꾸는 비밀번호 | 임시 비밀번호 | Temporary password | 초기 비밀번호 |
| 사용자가 로그인하지 못하게 함 / 다시 하게 함 | 비활성화 / 활성화 | Disable / Enable | 정지, 잠금, 차단 |
| 사용자 상태 | 활성, 첫 로그인 전, 비활성화됨 | Active, Never logged in, Disabled | |

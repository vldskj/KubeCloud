# 계정과 역할 설계

작성일: 2026-11-06, 고친 날: 2026-12-24 (기준 코드 main 58ce46a)
상태: 2026-12-24 사용자 승인

## 1. 목표

Fjord Cloud에 로그인과 권한을 넣는다. 지금은 주소를 아는 누구나 모든 프로젝트와 관리자 API를 쓸 수 있다(`backend/internal/httpapi/router.go:601`).

- 계정은 사람마다 하나. 역할로 권한을 나눈다.
- 일반 사용자는 멤버로 들어간 프로젝트만 보고 쓴다.
- 관리자는 사용자 기능을 모두 쓰고, 관리자 모드에서 클러스터, 머신 타입, 공용 이미지, 프로젝트, 사용자를 관리한다.

실패로 보는 것: 새 API를 추가할 때 권한 검사를 빠뜨려 그대로 열리는 것, 배포 순서 때문에 콘솔이 멈추는 것.

## 2. 범위

포함:

- 아이디와 비밀번호 로그인, 로그아웃, 세션, 비밀번호 변경
- 역할 `admin` / `user`, 프로젝트 멤버
- 사용자 만들기, 수정(이름, 역할), 비밀번호 초기화, 비활성화와 활성화
- 프로젝트 만들기, 수정(이름, 설명), 멤버 추가와 제거
- 모든 API의 권한 검사, 관리자 모드 메뉴 교체

제외:

- 회원가입, 비밀번호 찾기, 외부 인증(OIDC), 2단계 인증, API 토큰
- 프로젝트 안의 세부 역할, 프로젝트 한도, 작업 기록(감사 로그)
- 사용자 삭제와 프로젝트 삭제. 프로젝트를 지우면 DB 행이 함께 지워져(`ON DELETE CASCADE`) 클러스터에 가상 머신이 주인 없이 남으므로 따로 설계한다.
- HTTPS. 3절의 제한을 본다.

## 3. 방식

| 방식 | 장점 | 단점 |
|---|---|---|
| **A. 자체 계정, 권한 검사는 라우터 앞 한 곳 (고른 것)** | 외부 구성 요소가 없다. 새 경로가 생겨도 기본이 "막힘"이다 | 경로 규칙을 검사기가 알아야 한다 |
| B. 자체 계정, 경로마다 검사를 붙인다 | 각 경로에서 권한이 바로 보인다 | 하나 빠뜨리면 조용히 열린다. 경로가 70개 가까이 되고 다른 브랜치에서도 늘고 있다 |
| C. Keycloak 같은 외부 인증 | 여러 서비스가 같은 계정을 쓴다 | 설치하고 운영할 것이 하나 는다. 프로젝트 권한은 어차피 직접 만들어야 한다 |

자체 계정은 2026-11-06, 메뉴 교체는 2026-12-24에 사용자가 정했다. 검사 위치 A는 이 문서의 제안이다.

**알고 있는 제한:** kvirt 콘솔은 HTTP(`http://192.168.140.99`)라 비밀번호와 세션 쿠키가 암호화되지 않고 지나간다. 사내망 시험 환경으로만 쓰고, 외부에 열기 전에 HTTPS를 붙인다.

## 4. 데이터

```
users
  id                   text PRIMARY KEY     -- 로그인 아이디. 영문 소문자, 숫자, 하이픈, 2~32자
  display_name         text NOT NULL
  password_hash        text NOT NULL        -- bcrypt, cost 12
  role                 text NOT NULL        -- 'admin' | 'user'
  disabled             boolean NOT NULL DEFAULT false
  must_change_password boolean NOT NULL DEFAULT true
  created_at           timestamptz NOT NULL DEFAULT now()
  last_login_at        timestamptz

sessions
  id_hash     text PRIMARY KEY              -- 토큰의 SHA-256. 원문은 저장하지 않는다
  user_id     text REFERENCES users(id) ON DELETE CASCADE
  expires_at  timestamptz NOT NULL
  created_at  timestamptz NOT NULL DEFAULT now()

project_members
  project_id  text REFERENCES projects(id) ON DELETE CASCADE
  user_id     text REFERENCES users(id) ON DELETE CASCADE
  added_at    timestamptz NOT NULL DEFAULT now()
  PRIMARY KEY (project_id, user_id)
```

- 관리자는 멤버로 넣지 않아도 모든 프로젝트를 쓴다. 관리자를 멤버로 추가하지 않는다. 사용자를 관리자로 바꾸면 멤버 행은 남겨 두고, 다시 사용자로 바꾸면 그대로 쓴다.
- 마지막 활성 관리자는 비활성화하거나 역할을 내릴 수 없다(409 `LAST_ADMIN`). 동시에 두 요청이 와도 지켜지도록 한 트랜잭션에서 관리자 행을 잠그고 센다.
- 프로젝트 ID는 영문 소문자로 시작하고 소문자와 숫자만 20자까지다. 리소스 ID가 `프로젝트ID-이름`이라(`backend/internal/store/postgres.go:556`) 하이픈을 허용하면 프로젝트 `a`의 `b-c`와 프로젝트 `a-b`의 `c`가 같은 ID가 된다. 공용 이미지 ID가 `public-`으로 시작하므로 `public`도 막는다. 만든 뒤에는 바꾸지 않는다.

## 5. 인증

- 로그인하면 무작위 32바이트 토큰을 쿠키 `fjord_session`에 담는다. `HttpOnly`, `SameSite=Lax`, `Path=/`. `Secure`는 설정 `FJORD_COOKIE_SECURE`로 정하고 기본은 켬이다. HTTP인 kvirt와 로컬 개발에서만 끈다.
- 세션은 8시간, "로그인 상태 유지"를 고르면 7일이다. 쓴다고 늘어나지 않는다. 만료된 행은 로그인할 때 지운다.
- 아이디가 없거나, 비밀번호가 틀리거나, 비활성화된 계정이면 모두 같은 401 `LOGIN_FAILED`를 준다. 아이디가 없어도 bcrypt를 한 번 계산해 응답 시간으로 구분되지 않게 한다.
- 같은 아이디로 5분 안에 10번 실패하면 5분 동안 429 `LOGIN_LOCKED`를 준다. 횟수는 메모리에 둔다(API는 한 개만 뜬다, `deploy/dev/fjord.yaml`의 `replicas: 1`). 
- 남의 아이디를 일부러 잠가도 본인이 쓰던 브라우저는 잠기지 않는다. 로그인에 성공하거나 비밀번호를 바꾼 브라우저에 쿠키 `fjord_browser`(180일, `HttpOnly`, `Path=/api/v1/auth`)를 주고, 이 쿠키가 있으면 실패를 쿠키마다 따로 10번까지 센다. 다 쓰면 쿠키가 없는 것과 같다. 쿠키만으로는 로그인할 수 없다. 방식은 [OWASP Device Cookies](https://owasp.org/www-community/Slow_Down_Online_Guessing_Attacks_with_Device_Cookies)를 따른다.
  - 서명 키는 그 사용자의 비밀번호 해시다. 따로 둘 키나 테이블이 없고, 비밀번호가 바뀌거나 초기화되면 예전 쿠키는 통하지 않는다. 180일도 서명에 넣어 서버가 확인한다. 로그아웃과 비활성화는 쿠키를 무효로 하지 않는다. 비활성화된 동안에는 로그인 자체가 안 되고, 쿠키가 주는 것은 따로 세는 횟수뿐이다.
  - 남는 제한: 처음 쓰는 브라우저는 공격이 이어지는 동안 잠긴다. 새 사용자, 비밀번호가 초기화된 사용자, 첫 관리자도 그렇다. 여러 아이디로 로그인 요청을 쏟아부으면 비밀번호 확인 차례가 밀려 쓰던 브라우저도 503 `LOGIN_BUSY`를 받을 수 있다. 한 브라우저는 마지막에 로그인한 사용자만 기억한다.
  - IP별로는 세지 않는다. 2026-12-26 kvirt에서 `fjord-web`이 본 접속 주소는 클러스터 안의 주소 두 개뿐이었다. IP로 세면 한 사람의 실패로 모두 잠긴다.
- 비밀번호는 10자 이상, 72바이트 이하다. 72바이트는 bcrypt의 한계다.
- 임시 비밀번호는 서버가 만들어 응답으로 한 번만 준다. 관리자가 정하지 않는다. 임시 비밀번호로 로그인하면 바꾸기 전까지 다른 API는 403 `PASSWORD_CHANGE_REQUIRED`다.
- 비밀번호를 바꾸면 지금 세션만 남기고 그 사용자의 다른 세션을 지운다. 초기화나 비활성화는 모든 세션을 지운다.
- 첫 관리자: 사용자가 한 명도 없으면 `FJORD_BOOTSTRAP_ADMIN_PASSWORD`로 `admin`을 만들고 첫 로그인 때 바꾸게 한다. 값이 없으면 시작하지 않는다. 사용자가 이미 있으면 이 값을 읽지 않는다. 개발 환경에서만 `FJORD_BOOTSTRAP_ADMIN_KEEP_PASSWORD=true`로 짧은 비밀번호를 허용하고 첫 로그인 때 바꾸지 않게 할 수 있다. 기본은 끔이다.
- 하나뿐인 관리자가 비밀번호를 잊으면 콘솔로는 복구할 수 없다. DB에서 `password_hash`를 새 bcrypt 값으로, `must_change_password`를 true로 바꾸는 절차를 README에 적는다. 복구 기능은 만들지 않는다. 관리자를 둘 이상 두기를 권한다.
- 로그인 확인은 `Authenticator`(요청 → 사용자) 인터페이스 뒤에 두어 나중에 OIDC를 붙일 수 있게 한다.

## 6. 권한

라우터 앞의 검사기 하나가 경로를 보고 정한다. 표에 없는 `/api/v1` 경로는 관리자만 쓸 수 있다.

| 경로 | 허용 |
|---|---|
| `/healthz`, `GET /api/v1/health`, `POST /api/v1/auth/login` | 누구나 |
| `/api/v1/auth/*` 나머지 | 로그인한 사용자 |
| `GET /api/v1/projects` | 로그인한 사용자. 사용자는 멤버인 프로젝트만, 관리자는 전체 |
| `GET /api/v1/machine-types`, `/machine-types/custom` | 로그인한 사용자 |
| `/api/v1/projects/{p}/...` | 멤버 또는 관리자. 아니면 404 `PROJECT_NOT_FOUND`(있는지 숨긴다) |
| `/api/v1/admin/...`, `/api/v1/preflight`, 그 밖 | 관리자. 아니면 403 `ADMIN_REQUIRED` |

- 로그인하지 않았으면 401 `LOGIN_REQUIRED`.
- 검사기는 chi가 경로를 고를 때와 같은 문자열을 봐야 한다. chi는 `RawPath`가 있으면 그것을 쓰므로, 인코딩된 `/`로 두 판단이 갈리지 않는지 테스트한다.
- 다른 사이트의 요청: 상태를 바꾸는 모든 요청과 콘솔 WebSocket에 지금 있는 `ownPages`(`backend/internal/httpapi/origin.go`)를 적용한다. `Origin`이 없는 요청(브라우저가 아닌 클라이언트)은 통과한다.
- 열어 둔 콘솔과 이어 받는 로그는 연결할 때만 검사하면 권한을 잃은 뒤에도 계속된다. 1분마다 세션과 멤버를 다시 확인하고 아니면 끊는다.

## 7. API

| 메서드·경로 | 동작 |
|---|---|
| `POST /api/v1/auth/login` | `{id, password, remember}` → 내 정보와 쿠키 |
| `POST /api/v1/auth/logout` | 세션 삭제 |
| `GET /api/v1/auth/me` | 아이디, 이름, 역할, `mustChangePassword` |
| `PUT /api/v1/auth/password` | `{current, new}` |
| `GET/POST /api/v1/admin/users` | 목록(프로젝트 포함), 만들기 `{id, displayName, role, projectIds}` → 임시 비밀번호 |
| `PATCH /api/v1/admin/users/{id}` | `displayName`, `role`, `disabled` |
| `POST /api/v1/admin/users/{id}/reset-password` | 임시 비밀번호 |
| `GET/POST /api/v1/admin/projects` | 목록(멤버, 가상 머신, 컨테이너 수), 만들기 `{id, name, description}` |
| `GET/PATCH /api/v1/admin/projects/{id}` | 상세, 이름과 설명 수정 |
| `GET/POST /api/v1/admin/projects/{id}/members` | 멤버 목록, 추가 `{userIds}` |
| `DELETE /api/v1/admin/projects/{id}/members/{userId}` | 멤버 제거 |

## 8. 화면

시안: [캔버스](https://claude.ai/artifact/PjGL1uiFwBktxZqrqWCRTU)의 "로그인과 계정" 줄과 "LNB 구조와 근거".

- 로그인, 비밀번호 변경은 콘솔 틀 밖의 화면이다. 로그인하면 원래 가려던 주소로 보낸다.
- 관리자 모드를 켜면 왼쪽 메뉴를 통째로 바꾸고 프로젝트 선택기를 숨긴다. 관리자인지는 주소(`/admin/...`)로 정한다. 스위치는 관리자에게만 보인다. 켜면 클러스터로, 끄면 마지막 프로젝트로 간다. 브라우저에 저장하던 `fjord-admin-mode`는 없앤다.
- 어느 API든 401을 받으면 로그인 화면으로, `PASSWORD_CHANGE_REQUIRED`를 받으면 비밀번호 변경으로 보낸다. 로그아웃하면 받아 둔 데이터를 모두 비운다.
- 프로젝트가 하나도 없는 사용자에게는 "속한 프로젝트가 없습니다. 관리자에게 요청하세요."를 보여 준다. 관리자는 관리자 모드로 갈 수 있어야 한다.
- 용어표에 사용자, 관리자, 멤버, 임시 비밀번호, 비활성화를 추가한다.

## 9. 도입 순서

한 브랜치에서 만들고 한 번에 합친다. 중간 단계만 합치면 콘솔이 로그인 없이 막히거나 관리자 API가 열린 채로 남는다.

1. 스키마와 저장소, 첫 관리자
2. 로그인과 세션, 권한 검사기
3. 사용자·프로젝트·멤버 API
4. 콘솔: 로그인, 메뉴 교체, 계정 화면
5. e2e가 로그인하도록 고치기: `backend/e2e`는 `FJORD_E2E_USER`, `FJORD_E2E_PASSWORD`로, Playwright는 로그인한 상태를 저장해 쓴다
6. 배포

배포에서 지킬 것:

- kvirt는 main에 합치면 자동으로 배포되고 API는 `Recreate`라 새 파드가 못 뜨면 콘솔이 멈춘다. 브랜치 시험(`kvirt.sh try`)도 같은 매니페스트를 쓴다. **시험 전에** Secret `fjord-bootstrap-admin`을 먼저 만든다.
- `deploy/dev/fjord.yaml`에 Secret 참조(없어도 되는 것으로)와 `FJORD_COOKIE_SECURE=false`를 넣는다. 로컬 실행(`go run ./cmd/api`)에 필요한 값은 README에 적는다. `deploy/kvirt`가 `deploy/dev`를 바탕으로 쓰므로 개발용 Secret은 `deploy/dev/fjord.yaml`에 넣지 않는다. kvirt의 진짜 Secret을 덮어쓴다. `deploy/dev/postgres.yaml`처럼 kustomization에 넣지 않는 파일로 둔다.
- 브랜치 시험을 끝내는 `kvirt.sh done`은 main에 없는 테이블에 행이 있으면 거부한다(`scripts/kvirt.sh:78-102`). `admin`이 항상 있으므로 그대로는 끝낼 수 없다. 끝내기 직전에 `users`, `sessions`, `project_members`의 행을 SQL로 지운다. 공용 클러스터의 DB이므로 그때 사용자 확인을 받는다. `--force`는 다른 검사까지 건너뛰므로 쓰지 않는다. 시험 계정이 남지 않아 합친 뒤 첫 관리자가 Secret의 비밀번호로 다시 만들어진다.
- 이전 버전으로 되돌리면 로그인이 사라지고 다시 모두에게 열린다. 테이블이 사라지는 배포는 CI가 막지만, 브랜치 시험이 끝나 main으로 돌아올 때는 그렇다.
- 기존 프로젝트(`platform`, `data`)와 리소스는 그대로 둔다. 관리자가 사용자를 만들어 멤버로 넣는다.
- 작업 중인 이미지(`feat/images`)와 관리형 쿠버네티스(`feat/managed-kubernetes`) 브랜치는 프로젝트 경로 아래에 API를 두면 추가 작업 없이 검사를 받는다. e2e는 로그인하도록 맞춰야 한다.

## 10. 테스트

- 등록된 모든 경로를 돌며 로그인 없음, 멤버 아님, 멤버, 관리자로 요청해 표대로인지 본다. 경로가 늘면 자동으로 포함된다.
- 로그인: 같은 실패 응답, 잠금과 풀림, 만료, 비활성화, 비밀번호 변경 강제, 초기화 뒤 옛 세션 거부.
- 마지막 관리자 보호: 두 관리자를 동시에 비활성화하는 요청.
- 다른 `Origin`의 POST와 콘솔 WebSocket 거부. 멤버에서 빼면 열어 둔 콘솔이 1분 안에 끊긴다.
- 화면 e2e: 로그인 → 비밀번호 변경 → 프로젝트, 관리자 모드 켜고 끄기, 사용자 만들기 → 그 사용자로 로그인해 자기 프로젝트만 보이는지.

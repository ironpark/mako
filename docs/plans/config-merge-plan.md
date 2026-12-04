# Settings 전 구간 `config.json` 3-Way 병합 설계안

작성 기준일: 2026년 12월 4일. 분석 기준 커밋: `main` @ `9fe6c498` (`v0.10.4`, `protocol.Revision` 66). 관련 이슈: [#71](https://github.com/ironpark/mako/issues/71) (선행 PR: [#65](https://github.com/ironpark/mako/pull/65)). 상태: 구현 완료.

Settings 창과 로컬 설정 수정 경로가 `config.json`을 저장할 때, 메모리에 들고 있던 전체 구조체 사본을 덮어쓰는 대신 **원문 보존 문서(`config.Document`) 위에서 실제로 변경된 섹션·필드·항목만 디스크의 최신 상태와 3-way 병합**하도록 재설계한다. 기존에 누적되어 있던 국소 우회 코드(`withP2POnDisk`, `preserveDaemonOwned`, 비결정적 SSH ID 발급, 반쪽짜리 `env` 파서)는 모두 걷어내고 단일 불변식으로 통합한다.

---

## 1. 현황 진단 및 근본 원인

### 1.1 구조적 결함 두 가지

현재 설정 유실 버그와 예외 분기는 두 가지 구조 문제에서 비롯된다.

1. **파일 전체 덮어쓰기 API (`config.Save(*Config)`)**
   `config.Save`(`internal/wire/config/config.go:679-731`)는 호출자가 넘긴 `*Config` 전체를 직렬화해 파일을 교체한다. 이 때문에 다른 프로세스(데몬 P2P 동기화, 데몬 RPC, CLI, 다른 창, 수동 편집)가 그 사이 바꾼 섹션이 통째로 덮어써졌고, 이를 부분적으로 막기 위해 `Decision`·`TextModel`만 다시 읽어 덧씌우는 `preserveDaemonOwned`(`config.go:704-722`), 도메인 구조체 안에 `rawJSON`을 숨긴 `TextModel`(`config.go:108-196`), 락 밖에서 `P2P`만 읽어 합치는 `diskP2P()` / `withP2POnDisk()`(`internal/app/gui/meshsettings.go:98-132`)가 차례로 덧붙여졌다.
2. **GUI 상태 결합 (`m.cfg`의 이중 역할)**
   `gui.model.cfg`가 "현재 설정의 실시간 스냅샷"과 "공용 Save 폼(`m.Host`, `m.AgentDraft`)의 3-way 기준점(base)" 역할을 동시에 맡고 있다. 그 결과 즉시 저장 컨트롤(`saveMCPServer`, `persistIsolateHome` 등)이 `*m.cfg`를 갱신할 때 `P2P` 필드만 일부러 옛 값으로 남겨 두거나(`mcp.go:106-116`, `home_migrate.go:171-181`), `reloadSyncedConfig()`(`workspace.go:976-1033`)가 `*m.cfg`는 새 값으로 바꾸면서 편집 중인 비-P2P 호스트 필드와 `AgentDraft` 전체는 옛 값으로 방치해 다음 저장에서 외부 동기화 변경을 되돌리는 현상이 발생한다.

### 1.2 경로별 결함 목록

| 영역 | 위치 | 현재 동작과 결함 |
| :--- | :--- | :--- |
| **공용 Save 바** | `gui/host.go:375-441`, `gui/agents.go:154` | `p2p`만 디스크와 병합하고, `name`·`ssh_key`·`discovery`·`peers`·`shell`·`agents`와 미편집 섹션(`context_servers`, `ssh_hosts`, `project_dirs`, `workspace`, `isolate_home`, `handoff`, `ahp`, `devices`, `domain`)을 `*m.cfg` 기준으로 덮어쓴다. |
| **즉시 저장 (사본 기반)** | `gui/mcp.go:95`, `home_migrate.go:168`, `switchagent.go:619` | `*m.cfg` 전체 사본에 자기 값만 대입해 저장하므로 타 섹션을 덮어쓴다. `mcpServerCard`는 `Enabled` 토글과 `Settings` 저장이 서버 구조체 전체를 써서 같은 서버의 다른 필드(`Command` 포함)까지 덮어쓰며, `setHandoffBudget`은 저장 성공 전에 메모리 상태부터 바꾼다. |
| **즉시 저장 (`Load` 기반)** | `gui/sshhosts.go:466-563`, `gui/workspace.go:905-971`, `gui/settings.go:395-443` | 읽기와 쓰기가 하나의 락 안에 있지 않고, `SSHHosts`와 `ProjectDirs`는 창의 낡은 슬라이스(및 인덱스 `idx`)로 목록 전체를 교체해 외부 추가·수정 항목을 유실시킨다. 또한 파일 삭제 상태에서 `config.Load()`를 호출하면 새 무작위 `NodeID`가 생성된다. |
| **동기화 재로딩** | `gui/workspace.go:976-1033` | `hostDirty`면 `P2P` 외 필드를 갱신하지 않고, `agentsDirty`면 `AgentDraft` 전체를 갱신하지 않은 채 `*m.cfg`만 새 값으로 덮어써 미편집 행·필드까지 로컬 편집으로 둔갑시킨다. `IsolateHome`·`HandoffBudget`·`mcpTexts` 시그널 갱신도 빠져 있다. |
| **비결정적 SSH ID** | `wire/config/ssh.go:212-220` | 수동 편집으로 `"id"`가 비어 있거나 중복된 `ssh_hosts` 항목에 `NormalizeSSHHosts`가 매 읽기마다 `crypto/rand` ID를 새로 발급해, 데몬·GUI·재로딩 간 노드 식별자가 매번 달라진다. |
| **불완전한 `env` 파서** | `gui/agents.go:303-331` | `parseEnv`가 줄 전체에 `TrimSpace`를 걸고 값의 따옴표를 해석하지 않아, `FOO="bar"`가 리터럴 따옴표로 저장되고 후행 공백·줄바꿈·따옴표가 포함된 값의 `envText` ↔ `parseEnv` 왕복이 성립하지 않는다. |
| **시크릿 그랜트 우회 위험** | `wire/config/secrets.go:248-273`, `sys/secretref/grants.go:249-267` | `approveLocalEdits`는 `before.Digest() != after.Digest()`이고 `SyncedPast`에 없는 다이제스트면 무조건 승인한다. 피어가 동기화해 보류(`Waiting for approval`)된 명령 위에 로컬에서 `Model`이나 `Enabled`만 고쳐 3-way 병합하면 새 다이제스트가 만들어져 미검토 명령이 자동 승인(Confused Deputy)될 수 있다. |

---

## 2. 목표, 비목표 및 정식 동작 계약

### 2.1 목표

1. **전 구간 필드·항목 단위 3-Way 병합 및 범위 한정 패치**: GUI의 모든 저장 경로(공용 Save 바 + 8개 즉시 저장 컨트롤)와 CLI 부분 수정 경로, 데몬 `keepAddr`가 디스크의 최신 `config.json`과 충돌 없이 병합된다.
2. **식별자 기반 컬렉션 대응**: 배열 위치(index)가 아니라 에이전트명, 프로파일명(+개명 추적), MCP 서버 ID, SSH 호스트 ID, 정규화 폴더 경로, 환경변수 키로 항목을 대응시킨다.
3. **단일 파서 렌즈에 의한 의미적 동치(Semantic Equivalence)**: dirty 판정, 백그라운드 동기화 리베이스, 저장 시 3-way 병합이 동일한 정규화 도메인 변환기를 공유한다.
4. **동기화 시점 불변성(Sync-Timing Invariance)**: 외부 변경 후 `reloadSyncedConfig()`가 먼저 실행된 뒤 저장하든, 알림 전에 곧바로 저장하든 최종 디스크 상태가 완전히 일치한다.
5. **무관한 섹션·미지 키·파손 엔트리의 원문 보존**: 수정하지 않은 최상위 섹션과 `agents`/`context_servers`의 미편집·파손 엔트리는 재직렬화하지 않고 원문 JSON을 유지한다.
6. **보안 불변식 유지 및 강화**: PR #65의 `p2p.mesh` fail-closed 규칙과 `secret-grants.json`의 피어 동기화 보류 규칙을 모든 병합 경로에서 보장한다.

### 2.2 비목표

* **새 프로세스 간 락/재시도 프로토콜**: 기존 `config.LockFile`(`internal/wire/config/config.go:640`)을 읽기–병합–검증–쓰기 전 구간에 걸어 직렬화한다.
* **데몬(`makod`) 시작·핫리로드(`config.Load` / `FollowAgents`)의 임의 파손 섹션 무시**: 예컨대 `agents.*.sandbox`가 깨졌을 때 기본값으로 실행하면 샌드박스가 풀리는 fail-open 위험이 있으므로, 데몬 로드 경로는 기존대로 `p2p.mesh`(fail-closed)와 `text_model`(비활성 격리) 외 파손을 엄격히 거부한다.
* **Providers RPC(`Decision` / `TextModel`) 내부 필드 병합 및 별도 대화형 머지 모달 UI**.

### 2.3 정리·확정하는 동작 계약 (Breaking Changes 포함)

1. **`ENV` 편집 문법 정식화 (`agentspec.ParseEnv` / `FormatEnv`)**: `FOO="bar"`와 `FOO='bar'`는 값 `bar`로 파싱되어 `FOO=bar`와 동치가 된다. 리터럴 따옴표는 `FOO="\"bar\""` 또는 `FOO='"bar"'`로 표기한다(`config.json`에는 원래 `map[string]string`으로 저장되어 있으므로 기존 설정 파일 마이그레이션은 불필요하다).
2. **단일 섹션 타입 파손 격리**: 파일 전체의 JSON 문법 오류(`{corrupt`)나 비객체 루트(`[]`)는 모든 저장을 거부하지만, `{"name": 5, ...}`처럼 특정 섹션만 타입이 깨진 경우에는 해당 섹션 원문을 보존한 채 무관한 다른 섹션(`shell`, `handoff`, `isolate_home` 등)의 저장을 허용한다(`name` 자체를 저장하려 할 때만 거부).
3. **`NormalizeSSHHosts`의 결정적 ID 부여**: `"id"`가 없거나 중복된 수동 편집 `ssh_hosts` 항목은 `crypto/rand` 대신 `(Host, User, Port, Name, 순번)` 해시로 결정적 8바이트 hex ID를 부여한다. 명시적 생성(`NewSSHHostID`)은 그대로 유지한다.
4. **레거시 우회 코드 제거 및 CLI 통합**: `diskP2P()`, `withP2POnDisk()`, `withoutP2P()` 리플렉션 병합과 `Save`의 `preserveDaemonOwned` 재언마샬 덧씌우기를 제거하고, CLI(`mako ssh`, `mako projects dirs`) 및 데몬 `keepAddr`도 모두 `config.Edit`를 사용하도록 통일한다.
5. **보류된 시크릿 소비자의 부수적 자동 승인 차단**: 피어 동기화로 보류된 소비자에서 실행 정의(`Command`, `Args`, `Refs`)를 직접 수정하지 않고 `Model`·`Effort`·`Enabled` 등만 바꾼 저장은 보류를 해제하지 않고 새 다이제스트로 보류를 승계한다.

---

## 3. 전체 아키텍처

```mermaid
flowchart TD
    subgraph GUI ["Layer 3 · GUI 편집 세션 및 컨트롤 (internal/app/gui)"]
        FORM["공용 Save 폼 초안<br/>m.Host + m.AgentDraft(OrigAgent, OrigProfile)"]
        FBASE["분리된 폼 기준점<br/>m.formBase (m.cfg와 분리, 미완성 필드 핀 고정)"]
        IMM["즉시 저장 컨트롤<br/>MCP(Enabled / Settings+mcpTextBase)<br/>SSH(Modal+baseHost / Toggle / Remove)<br/>ProjectDirs(Add / Remove / SetDefault)<br/>IsolateHome · Handoff · Workspace.*"]
        LIVE["실시간 스냅샷 m.cfg + 반응형 시그널"]
    end

    subgraph DOMAIN ["Layer 2 · 정규화 렌즈 및 순수 도메인 3-Way 병합 (internal/wire/config, agentspec, mcp)"]
        LENS["정식 파서·정규화기<br/>SplitArgs/JoinArgs · ParseEnv/FormatEnv<br/>mcp.ParseSettings(UseNumber) · NormalizeSSHHosts(결정적 ID)"]
        MERGE["순수 도메인 3-Way 병합기 (merge.go)<br/>MergeConfig · MergeP2P · MergeAgents(+Rename)<br/>MergeContextServers · MergeSSHHosts · MergeProjectDirs"]
        GRANTS["시크릿 그랜트 판정기 (secrets.go)<br/>보류(Held) 소비자의 미확인 흡수·비명령 편집 시 MarkSynced 승계"]
    end

    subgraph DOC ["Layer 1 · 원문 보존 JSON 문서 및 트랜잭션 (internal/wire/config/doc.go)"]
        RD["ReadDocument(path)<br/>[]rawMember 스트리밍 스캔 (foldKey 공유)<br/>섹션·엔트리 독립 디코딩 · null≡누락 정규화"]
        ED["Edit(fallback, fn)<br/>LockFile 안에서 Read → Mutate/Merge → Validate<br/>변경 섹션만 직렬화 → Grants 갱신 → fsutil.Write"]
    end

    DISK[("config.json")]

    FORM --> ED
    FBASE --> MERGE
    IMM --> ED
    ED --> RD
    ED --> MERGE
    MERGE --> LENS
    ED --> GRANTS
    RD <--> DISK
    ED --> LIVE
```

---

## 4. 계층별 상세 설계

### 4.1 Layer 1: 원문 보존 `config.Document`와 `config.Edit` (`internal/wire/config/doc.go`)

`config.json`을 최상위 멤버 순서와 원문 JSON을 보존하는 `Document`로 읽고, 트랜잭션 안에서 수정 요청된 섹션·엔트리만 다시 직렬화한다.

```go
type rawMember struct {
    Key    string          // 파일에 기록된 원래 키 표기
    Folded string          // foldKey(Key) — encoding/json 매칭 기준 키
    Value  json.RawMessage // 컴팩트 원문 JSON
}

type Document struct {
    Exists bool
    Config Config // 정상 디코딩된 섹션들의 도메인 값 (기본값·TakeShell·정규화 반영)

    members    []rawMember      // 최상위 JSON 객체 멤버 순서 그대로 보존
    sectionErr map[string]error // 섹션별 디코딩 오류 (중복 키 포함)
    dirty      map[string]bool  // 이번 트랜잭션에서 수정된 최상위 섹션 집합

    // agents와 context_servers는 엔트리 단위 원문 보존 및 파손 격리를 수행한다.
    agentMembers  []rawMember
    badAgents     map[string]error
    dirtyAgents   map[string]bool

    serverMembers []rawMember
    badServers    map[string]error
    dirtyServers  map[string]bool
}

type EditResult struct {
    Saved   *Config
    Changed bool
    Report  MergeReport
}

func ReadDocument(path string) (*Document, error)
func Edit(fallback *Config, fn func(doc *Document) (ConsumerEditTrace, MergeReport, error)) (EditResult, error)
```

#### 동작 규칙
1. **부재 vs 문법 오류 구분**:
   * `os.IsNotExist`: `Exists: false, err: nil`을 반환하며 파일을 생성하지 않는다. `Edit`에서 `Exists == false`이면 `fallback`(창의 기존 `NodeID` 포함)으로 초기 문서를 구성해 기록한다.
   * JSON 문법 오류, 잘린 입력, 최상위가 `{...}` 객체가 아닌 값(`null`, `[]`, 스칼라): 즉시 에러를 반환하고 디스크를 건드리지 않는다.
2. **스트리밍 스캔 및 중복 키 격리**:
   * `mesh.go:1086`의 `foldKey`를 공용화해 표준 `json.Decoder`로 최상위 멤버를 순서대로 읽는다.
   * `"p2p"`가 2회 이상 등장하면 기존 `Config.meshAcrossP2P`(`mesh.go:1068`)를 적용해 `P2P.Mesh`가 `writtenTwice` fail-closed 상태가 되게 한다.
   * 그 외 알려진 섹션 키가 2회 이상 등장하면 앞선 블록이 소실되지 않도록 `sectionErr[key]`를 기록하고, 타 섹션 저장 시 중복 `rawMember`를 원문 순서대로 보존한다(해당 섹션 자체 수정은 거부).
   * 알 수 없는 최상위 키는 `members`에 그대로 남아 위치와 원문이 보존된다.
3. **섹션·엔트리 독립 디코딩 및 `null` ≡ 누락 정규화**:
   * 초기 `doc.Config`는 `Default()` + `SSHKey: DefaultSSHKey()`에서 출발하되 `Agents`는 빈 맵으로 둔다(내장 에이전트는 `agentspec.Lookup`으로 해석).
   * 최상위 섹션이 없거나 원문이 `null`이면 누락과 동일하게 처리한다(`"ssh_key": null` → `DefaultSSHKey()`, `"ssh_key": ""` → 빈 값; `"discovery": null` → 기본값; `"agents": null`·`"context_servers": null`·`"project_dirs": null`·`"ssh_hosts": null` → 빈 컬렉션).
   * 섹션 디코딩 실패 시 `sectionErr[section]`만 기록하고 나머지 섹션은 정상 디코딩한다.
   * `agents`와 `context_servers`가 JSON 객체이면 내부 멤버도 `[]rawMember`로 스캔한다. 파손된 엔트리(`"broken": 123`)는 `badAgents`/`badServers`로 격리되어 다른 에이전트·서버 저장을 막지 않으며, 수정되지 않은 정상 엔트리(구형 배열 표기 `"omp": ["my-omp"]` 포함)도 원문 그대로 유지된다.
   * 구형 `agents["shell"]`은 읽기 시 `TakeShell()` 규칙으로 `doc.Config.Shell`에 반영하고, `shell` 또는 `agents`가 수정될 때 원자적으로 `shell` 기록 + `agents` 내 `"shell"` 제거를 수행한다.
4. **원자적 쓰기 (`Edit`)**:
   * `LockFile(path)` 획득 → `ReadDocument(path)` → `fn(doc)` → 수정 대상 섹션/엔트리에 `sectionErr`/`bad*`가 있으면 거부 → 수정된 섹션만 2-space indent 마샬링(`omitempty`/`omitzero` 준수, 신규 섹션은 `Config` 구조체 필드 순서 위치에 삽입, 미수정 멤버는 원문 유지) → 바이트 동일 시 무쓰기 반환 → `updateSecretGrants` → `fsutil.Write`.

---

### 4.2 Layer 2: 정식 파서·정규화기 및 도메인 3-Way 병합 (`internal/wire/config/merge.go`)

#### 4.2.1 정식 파서·정규화기

1. **전단사 환경변수 파서·포매터 (`internal/agent/agentspec/spec/env.go`)**
   * `ParseEnv(text string) (map[string]string, error)` / `FormatEnv(env map[string]string) string`을 도입하고 `gui.parseEnv`/`envText`를 제거한다.
   * 빈 줄과 `#` 주석 줄을 건너뛰고 첫 `=`에서 키·값을 나눈다. 키 주변 공백은 제거하며 빈 키·공백 포함 키는 에러로 거부한다.
   * 값 양끝 수평 공백(`' '`, `'\t'`)을 제거한 뒤 `"..."`는 `\"`, `\\`, `\n`, `\r`, `\t` 이스케이프를 해석하고(닫는 `"` 누락 및 후행 잔여 문자는 에러), `'...'`는 리터럴 문자열을 취하며(닫는 `'` 누락은 에러), 비인용 값은 그대로 사용한다.
   * `FormatEnv`는 정렬된 `KEY=value` 줄을 출력하되, 값에 선행/후행 공백, 제어문자(`\n`, `\r`, `\t`), 양끝 따옴표(`"`/`'`)가 있을 때만 큰따옴표 이스케이프 표기(`KEY="..."`)를 쓴다.
   * 모든 `map[string]string`에 대해 `ParseEnv(FormatEnv(m)) == m`이 성립하며, `FOO=bar`·`FOO = bar`·`FOO="bar"`·`FOO='bar'`와 주석·빈 줄·순서 차이가 모두 동일 맵으로 정규화된다.
2. **결정적 SSH 호스트 ID 정규화 (`internal/wire/config/ssh.go`)**
   * `NormalizeSSHHosts`에서 `h.ID == ""`이거나 앞선 항목과 `ID`가 겹치면 `sha256("mako-ssh-host\x00" + lower(h.Host) + "\x00" + h.User + "\x00" + strconv.Itoa(h.Port) + "\x00" + h.Name + "\x00" + strconv.Itoa(seq))[:8]` hex 값을 부여한다.
3. **정밀도 보존 JSONC 파서 (`internal/dev/mcp/settings.go`)**
   * `mcp.ParseSettings`가 `json.Decoder.UseNumber()`를 사용해 64비트 정수를 손실 없이 유지하고, 공백 입력과 `"null"`을 모두 `nil`로 정규화한다.

#### 4.2.2 도메인 동치 비교 기준 (`eq(a, b)`)

| 대상 | 정규화 동치 기준 | 구분해야 하는 경계 |
| :--- | :--- | :--- |
| 일반 문자열 | `strings.TrimSpace` | `Config.SSHKey`: `""`(키 안 씀) ≠ 누락/`null`(`DefaultSSHKey()`) |
| `p2p.listen`, `p2p.mesh.advertise` | 유효 시 `HostPort()` / `AdvertiseAddr()` 정규화(`localhost`≡`127.0.0.1`, `:04243`≡`:4243`), 무효 시 트림 원문 | |
| 정수 필드 (`mesh.net_id`, `ssh_hosts.port`, `handoff.budget_tokens`) | 파싱된 정수값 비교 (`"042"` ≡ `42`), `handoff`는 `NormalizeHandoffBudget`(`0` ≡ `16000`) | `ssh_hosts.port`: `0`(기본/ssh_config) ≠ `22`(명시 포트) |
| 열거값·별칭 | `EffectiveParticipation()`(`""`≡`"light"`, `Relay:true`≡`"contributor"`), `SSHHost.EffectiveMode()`(`""`≡`"auto"`), `Protocol` 소문자, `ACP.EffectiveVersion()`(`"auto"`≡`""`, `"1"`≡`"v1"`) | `mesh.admission`: 인식 불가 오타 값은 정리 시 편집으로 잡히도록 별도 구분 |
| `sandbox` | `Agent.Sandbox`: `""` ≡ `"off"` | **`Profile.Sandbox`: `""`(에이전트 상속) ≠ `"off"`(명시 해제)** |
| `*bool` 필드 | **2상태(`nil` ≡ `&true`)**: `P2P.LAN`, `P2P.I2PFallback`, `Agent/Profile.AllowAgent`, `Agent/Profile.AllowTemplate`, `Agent.Claude.*Fallback/AutoMemory`, `mcp.Server.Enabled`, `Workspace.SyncPlugins/SyncAgents` | **3상태(`nil` ≠ `&true` ≠ `&false`)**: `Agent.Enabled`, `Agent/Profile.Fast`, `Profile.Yolo`, **`Profile.Claude.AgentsMDFallback/AutoMemory`**, `Workspace.Sync` |
| `permission` / `yolo` / `args` | `LiftYoloArgs` 적용 후 `Args` 슬라이스와 해석된 `Permission` 비교 | |
| `command`, `args`, `extra_args` | `agentspec.SplitArgs` 결과 `[]string`; 내장 에이전트의 빈 `Command` ≡ `Builtin[name]` | 인자 순서는 유의미함 |
| `env` 맵 | `agentspec.ParseEnv` 결과 `map[string]string` (키별 값 비교) | |
| `mcp.Server.Settings` | JSON 객체면 `null` 값 속성을 누락과 동치로 정규화한 재귀 비교, 비객체면 컴팩트 토큰 비교 (`null`/빈값/누락 모두 `nil`) | |

#### 4.2.3 스칼라 및 컬렉션 3-Way 병합 규칙

스칼라 필드는 정규화 동치 `eq` 위에서 다음 규칙을 따른다.
* `eq(ours, base)` → **`theirs`** (미편집: 디스크 값·원문 유지)
* `!eq(ours, base) && eq(ours, theirs)` → **`theirs`** (수렴: 편집 해제, 디스크 표기 채택)
* `!eq(ours, base) && !eq(ours, theirs)` → **`ours`** (`!eq(theirs, base)`이면 `MergeReport.Overrode` 기록)

키 기반 컬렉션은 식별자로 매칭하며, 삭제와 편집이 충돌하면 **대칭적 편집 우선(Symmetric Edit-Wins)**을 적용한다.

```go
type MergeReport struct {
    Overrode []string // 양쪽이 다르게 수정해 페이지 값으로 저장한 경로
    Kept     []string // 페이지에서 삭제했으나 디스크에서 수정되어 남겨 둔 항목
    Revived  []string // 디스크에서 삭제되었으나 페이지 편집·개명으로 다시 만든 항목
}

type Rename struct {
    From string
    To   string
}
```

| 컬렉션 | 식별 키 | 병합 규칙 |
| :--- | :--- | :--- |
| `env` (`shell`, `agents`, `profiles`, `mcp.command`) | 변수명 `VAR` | 변수 키별 3-way 병합. 삭제 vs 값 수정 시 Edit-Wins 적용. |
| `agents` | 에이전트명 (`OrigAgent` 개명 포함) | 미편집 내장 에이전트는 디스크에 새로 펼치지 않는다. 커스텀 에이전트는 키별 3-way 병합하며, 부모 에이전트 삭제와 하위 프로파일 추가·수정이 부딪히면 Edit-Wins로 보존한다. |
| `agents.*.profiles` | 프로파일명 + `Rename{From: OrigProfile, To: Profile}` | `OrigProfile != "" && OrigProfile != Profile`이면 `base[OrigProfile]`·`ours[Profile]`·`theirs[OrigProfile]`를 필드별 3-way 병합해 디스크의 원래 위치에서 이름만 `Profile`로 바꾼다. 디스크에 이미 별개의 `Profile`이 추가돼 있으면 충돌 에러로 저장을 거부한다. 신규 프로파일은 디스크 목록 뒤에 추가한다. |
| `profiles.*.context_servers` | 모드(`nil` 전체 vs 선택 목록) + 서버 ID 집합 | `nil`과 `[]`를 엄격히 구분한다. 양쪽 모두 선택 목록(`!= nil`)이면 디스크 순서를 유지한 채 `(theirs ∪ (ours \ base)) \ (base \ ours)`를 수행한다. |
| `context_servers` | 서버 ID | `Enabled`, `Command`(내부 `Env` 포함), `Settings`(객체면 속성별 재귀 3-way, 비객체면 값 단위)를 독립 병합한다. 병합 결과 세 필드가 모두 기본값일 때만 엔트리를 제거한다. |
| `ssh_hosts` | `SSHHost.ID` | 11개 필드를 개별 3-way 병합한다. 순서는 디스크 기준, 신규 호스트는 뒤에 붙인다. |
| `project_dirs` | `filepath.Clean(ExpandHome(dir))` | 확장 경로 키로 3-way 순서 집합 병합(디스크의 `~/...` 표기 우선). 기본 폴더(`index 0`)는 페이지가 `base[0]` 대비 바꿨을 때만 `ours[0]`을 선두로 올린다. |
| `peers`, `discovery.tailnet_hosts`, `devices.share`, `ahp.origins` | 정규화 문자열 원소 | 디스크 순서를 유지하며 `(theirs ∪ (ours \ base)) \ (base \ ours)` 병합. |
| `p2p` 및 `p2p.mesh` | 구조체 필드 + `mesh` 규칙 | 스칼라 필드는 동일 3-way 규칙으로 병합한다. `mesh` 미편집 시 `theirs.Mesh` 원문(줄바꿈된 `floodfills` 및 파손 원문)을 유지하되 `Listen` 변경 시 최신 `theirs.Mesh`와 `ValidateMesh()`를 수행한다. `NetID` 비우기(메시 탈퇴)는 항상 허용하며, 그 외 `mesh` 편집이 새로 파손된 디스크 `mesh`나 `meshHeld` 상태와 만날 때는 PR #65 규칙대로 저장을 거부한다. |

---

### 4.3 보안 불변식: `secret-grants.json` 보류 승계 (`internal/wire/config/secrets.go`)

`SecretConsumer.Digest()`는 실행 명령(`Command`, `Args`, `Refs`)과 정책 필드를 함께 해시하므로, 보류 중인 소비자에 부수 필드가 병합되어 다이제스트가 바뀌었다고 자동 승인해서는 안 된다. `secretref.Grants`에 `IsHeld(key string, c Consumer) (bool, error)`를 두고 저장 시 소비자별로 다음 규칙을 강제한다.

1. **디스크에서 미보류 상태(`!IsHeld(key, before[key])`)**: 다이제스트가 변경된 소비자는 로컬 편집이므로 `ApproveLocalEdit(key, after[key])`를 호출한다.
2. **디스크에서 보류 상태(`IsHeld(key, before[key])`)**:
   * (a) 3-way 병합 과정에서 `theirs != base`인 미확인 실행 필드(`Command`, `Args`, `Refs` — 프로파일의 경우 상위 에이전트 상속분 포함)를 흡수하지 않았고, **동시에** (b) 이번 저장에서 사용자가 해당 소비자의 실행 정의(`Command`, `Args`, `Refs`) 자체를 `base` 대비 직접 수정했을 때만 `ApproveLocalEdit(key, after[key])`를 호출한다.
   * 그 외 모든 다이제스트 변경(낡은 창의 `Model` 편집과 디스크의 보류 명령이 합쳐진 경우, 또는 승인 카드를 누르지 않은 채 `Model`·`Effort`·`Enabled`만 바꾼 경우)은 **`grants.MarkSynced(key, after[key])`를 호출해 새 병합 다이제스트로 보류를 그대로 승계**한다.

---

### 4.4 Layer 3: GUI 기준점 분리, 의도 범위 저장, 비파괴 리베이스 (`internal/app/gui`)

#### 4.4.1 `m.cfg`와 편집기 기준점 분리

`m.cfg`는 항상 디스크에서 마지막으로 확인된 전체 설정 스냅샷만 담는다. 각 지연 편집기는 자신이 담당하는 범위에 대해서만 전용 기준점을 유지한다.

```go
type hostFormBase struct {
    Config     config.Config    // Name, SSHKey, Discovery, Peers, P2P, Shell, Agents 기준 스냅샷
    SectionErr map[string]error // 마지막 읽기 시점의 섹션 파손 상태
    Pinned     hostPinnedFields // 미완성 입력 중인 필드의 직전 유효 기준값
}
```

* **`m.formBase hostFormBase` (`model.go`)**: 공용 Save 바(`m.Host`, `m.AgentDraft`) 전용 기준점. 즉시 저장 컨트롤들과 수정 대상 섹션이 서로소(disjoint)이므로 즉시 저장이 `m.cfg`를 갱신해도 `m.formBase`는 오염되지 않는다.
* **`agentDraft.OrigAgent, OrigProfile string` (`agents.go`)**: 기준점의 원래 식별자(신규 추가 행은 `""`).
* **`m.ext.mcpTextBase map[string]json.RawMessage` (`extstate.go`)**: 서버별 `Settings` 입력창의 기준 JSON.
* **`m.SSH.baseHost *config.SSHHost` (`sshhosts.go`)**: SSH 호스트 편집 모달 진입 시점의 스냅샷(신규 추가 시 `nil`).

#### 4.4.2 저장 경로 및 CLI 일원화

모든 설정 쓰기는 `config.Edit`를 통하며, 디스크 쓰기 성공 전에는 메모리 상태나 시그널을 먼저 변경하지 않는다.

* **`saveHost()`**: `m.formBase` 대비 의미 변경이 있는 섹션만 `config.Edit` 안에서 3-way 병합한다. 재시작 안내(`agentsOnly`)는 저장 직전 디스크 값과 저장 결과의 차이로 계산하며, `MergeReport`(`Overrode`/`Kept`/`Revived`)가 있으면 `HostNote`에 함께 표시한다.
* **MCP (`setMCPServerEnabled` / `saveMCPServerSettings` / `saveMCPServer`)**: 토글은 `enabled`만, 설정 저장 버튼은 `(mcpTextBase[id], raw, disk.Settings)`만 병합해 패치한다.
* **SSH 호스트 (`submitSSHHost` / `setSSHHostDisabled` / `removeSSHHost`)**: 모달 제출은 `baseHost == nil`이면 추가, 있으면 `baseHost.ID` 항목을 필드별 3-way 병합한다. 비활성화 토글은 해당 `ID`의 `Disabled`만 바꾸고, 삭제는 클릭 당시 스냅샷과 디스크 항목이 동치면 제거, 수정됐으면 유지(`Kept`) + 토스트 안내 및 목록 갱신을 수행한다.
* **기본 폴더 (`addProjectDir` / `removeProjectDir` / `setDefaultProjectDir`)**: 슬라이스 인덱스(`idx`) 클로저 대신 클릭된 경로 문자열을 캡처해 `config.Edit`에서 정규화 경로 키로 반영한다.
* **단일 필드 토글·예산 (`persistIsolateHome`, `setHandoffBudget`, `setWorkspaceSync`, `setPluginSync`, `setAgentSync`)**: 자기 필드 하나만 패치하고 성공 후 시그널을 갱신한다.
* **`revertHost()` / `openSettings()`**: `ReadDocument(path)`로 최신 문서를 읽어(`Exists == true`인 경우) 정상 디코딩 섹션을 `m.cfg`·`m.formBase`·`m.Host`·`m.AgentDraft`에 동기화하고 `meshEditsOverABreak = false`로 초기화한다.
* **CLI 및 데몬 피어 저장 (`cmd/mako/ssh.go`, `cmd/mako/projects.go`, `daemon/access.go`, `mobiled/access.go`)**: `Load` + `Save` 전체 덮어쓰기를 `config.Edit` 섹션 수정으로 교체한다.

#### 4.4.3 백그라운드 동기화 비파괴 리베이스 (`reloadSyncedConfig`)

1. `config.ReadDocument(path)`로 읽어 무관한 파손 섹션이 정상 동기화 반영을 막지 않게 한다.
2. **필드별 리베이스**:
   * `eq(oldBase.F, disk.F)`: 사용자의 입력 문자열을 그대로 유지한다(커서·후행 공백 보존).
   * `!eq(oldBase.F, disk.F) && eq(ours.F, oldBase.F)`: 초안 필드를 `disk.F`로 갱신하고 `formBase.F = disk.F`로 전진시킨다.
   * `!eq(oldBase.F, disk.F) && eq(ours.F, disk.F)`: 초안 필드를 `disk.F`의 정규 표기로 맞추고 `formBase.F = disk.F`로 전진시켜 편집 상태를 해제한다(수렴).
   * `!eq(ours.F, oldBase.F) && !eq(ours.F, disk.F)`: 사용자 텍스트를 유지하고 `formBase.F = disk.F`로 전진시킨다.
   * **미완성·파싱 불가 입력 핀 고정**: 현재 입력이 파싱 에러(`ParseEnv`, `SplitArgs`, `ParseSettings`, 무효 `NetID`) 상태이면 사용자 텍스트를 유지하면서 해당 필드의 `formBase` 값을 직전 유효 기준값으로 고정(pin)해, 입력 완성 후 저장할 때 동기화로 들어온 형제 키가 삭제 처리되지 않게 한다.
3. **행·시그널 갱신**: `AgentDraft`는 `(OrigAgent, OrigProfile)` 대응으로 행 `ID`와 접힘 상태(`advancedOpen`)를 보존하며 리베이스하고, 열려 있는 `mcpTexts`와 `IsolateHome`·`HandoffBudget`까지 빠짐없이 갱신한다.

---

## 5. 이슈 #71 케이스별 동작 명세

| # | 케이스 | 동작 명세 |
| :--- | :--- | :--- |
| **1** | **동기화가 페이지 편집값과 같은 값을 가져옴** | 리베이스·병합에서 `eq(ours, disk)`이면 `formBase`가 `disk`로 전진하고 초안이 정규화되어 더 이상 편집으로 취급되지 않는다. 이후 다른 동기화 값이 오면 그대로 따라간다. |
| **2** | **다르게 쓰였으나 같게 읽히는 값(공백, 대소문자, `042`↔`42`, env 따옴표)** | `hostDirty`·리베이스·병합이 모두 정식 파서(`TrimSpace`, 정수 파싱, 열거값 정규화, `SplitArgs`, `ParseEnv`, `ParseSettings`)를 거친 도메인 값으로 비교하므로 편집 아님으로 판정된다. |
| **3** | **`null`과 누락된 설정은 같음** | `ReadDocument`와 정규화기가 최상위·중첩 `null`을 누락과 동일하게 처리한다(`Profile.ContextServers`의 `[]`와 `Config.SSHKey`의 `""`만 명시적 값으로 구분, `p2p.mesh` 내부 `null` fail-closed는 유지). |
| **4** | **페이지에서 이름 변경 + 디스크에서 내용 편집** | 프로파일·커스텀 에이전트는 `OrigProfile`/`OrigAgent`로 `theirs[Orig]`와 매칭해 필드별 3-way 병합 후 새 이름으로 옮긴다(새 이름 중복 존재 시 거부). SSH 호스트는 `ID`로 매칭되어 `Name` 변경과 타 필드 수정이 함께 반영된다. |
| **5** | **한쪽 삭제 + 다른 쪽 편집** | 대칭적 편집 우선(Symmetric Edit-Wins): 디스크 삭제+페이지 편집은 `Revived`, 페이지 삭제+디스크 편집은 `Kept`(UI 최신화 + 안내 후 재삭제 시 제거). 동기화 선행 여부와 무관하게 같은 결과로 수렴한다. |
| **6** | **서로 다른 읽기 시점의 여러 창이 차례로 저장** | 창마다 독립 기준점을 들고 `LockFile` 안에서 최신 `Document`에 자기 변경분만 병합한 뒤 기준점을 전진시키므로 모든 창의 변경이 누적 보존된다. |
| **7** | **디코드되지 않는 디스크 섹션 보존** | `Document`가 최상위 `[]rawMember`와 `agents`/`context_servers` 엔트리 `rawMember`를 유지하므로, 깨진 섹션·엔트리는 타 섹션 저장 시 원문 그대로 남고 해당 파손 대상을 직접 저장할 때만 거부된다. |

---

## 6. 변경 파일 및 단계별 구현 순서

### 6.1 변경 파일

| 구분 | 경로 | 변경 내용 |
| :--- | :--- | :--- |
| **신규** | `internal/agent/agentspec/spec/env.go`, `env_test.go` | 따옴표·이스케이프·공백 지원 전단사 `ParseEnv` / `FormatEnv` (`agentspec` 재노출 포함) |
| **신규** | `internal/wire/config/doc.go`, `doc_test.go` | `Document`(`[]rawMember` 최상위 + `agents`/`context_servers` 엔트리 격리), `ReadDocument`, `Edit`, `null`≡누락 정규화 |
| **신규** | `internal/wire/config/merge.go`, `merge_test.go` | 전 섹션 정규화 동치기(`Same*`) 및 도메인 3-way 병합기(`Merge*`, `P2P` 포함), `MergeReport`, `ConsumerEditTrace` |
| **신규** | `internal/app/gui/configsave.go`, `configsave_test.go` | `hostFormBase`, `editConfig`, `saveHost` 섹션 병합, `reloadSyncedConfig` 전 섹션 비파괴 리베이스 |
| **수정** | `internal/wire/config/ssh.go`, `ssh_test.go` | `NormalizeSSHHosts` 미지정/중복 ID의 결정적 해시 생성 |
| **수정** | `internal/dev/mcp/settings.go`, `mcp_test.go` | `ParseSettings`의 `UseNumber()` 정밀도 보존 및 `"null"` → `nil` 정규화 |
| **수정** | `internal/sys/secretref/grants.go`, `internal/wire/config/secrets.go` | `Grants.IsHeld` 추가, 보류 소비자의 미확인 흡수·비명령 편집 시 `MarkSynced` 보류 승계 |
| **수정** | `internal/wire/config/config.go`, `mesh.go` | `foldKey` 공용화, `Save`의 `preserveDaemonOwned` 재언마샬을 `Document` 보존 경로로 통합 |
| **수정** | `internal/app/gui/model.go`, `extstate.go`, `settings.go` | `m.formBase`, `m.ext.mcpTextBase` 추가, `hostDirty` 정규화 비교, `openSettings` 정비, `projectDirsSection` 경로 기반 액션화 |
| **수정** | `internal/app/gui/host.go`, `agents.go`, `meshsettings.go` | `OrigAgent`/`OrigProfile` 추가, `gui.parseEnv`/`envText` 및 `diskP2P`/`withP2POnDisk`/`withoutP2P` 제거, `saveHost`/`revertHost` 전환 |
| **수정** | `internal/app/gui/mcp.go`, `sshhosts.go`, `workspace.go`, `home_migrate.go`, `switchagent.go`, `i18n/ko.go` | 즉시 저장 8개 경로 `editConfig` 전환, `baseHost` 도입, `Handoff` 선행 상태 변경 수정, 한국어 메시지 추가 |
| **수정** | `cmd/mako/ssh.go`, `cmd/mako/projects.go`, `internal/app/daemon/access.go`, `internal/app/mobiled/access.go` | CLI `ssh`/`projects dirs` 및 데몬 `keepAddr`의 `config.Edit` 전환 |
| **수정** | `internal/app/gui/settings_test.go` | `TestASaveOverAConfigThatDoesNotReadIsRefused`(`1229`)를 문법 파손 전체 거부와 `"name": 5` 섹션 격리 보존 테스트로 분리 |

### 6.2 구현 순서

1. **Phase 1 — 기반 파서·정규화 정비**: `agentspec.ParseEnv`/`FormatEnv`, `mcp.ParseSettings`(`UseNumber`), `config.NormalizeSSHHosts`(결정적 ID) 구현 및 단위 테스트.
2. **Phase 2 — `config.Document` 및 시크릿 보류 승계**: `ReadDocument`, `Edit`, 2단계 `rawMember` 보존, `null`≡누락 정규화, `Grants.IsHeld` 및 `updateSecretGrants` 구현·테스트.
3. **Phase 3 — 도메인 3-Way 병합 엔진**: `P2P`를 포함한 전 섹션 동치 비교기·병합기(`merge.go`) 구현 및 케이스 1~6·대수적 성질 테스트.
4. **Phase 4 — CLI·데몬 및 GUI 즉시 저장 경로 전환**: `m.formBase` 도입, 즉시 저장 8개 컨트롤과 CLI `ssh`/`projects dirs`, `keepAddr`를 `config.Edit`로 이관하고 `withP2POnDisk` 삭제.
5. **Phase 5 — 공용 Save 폼·리베이스 전환 및 회귀 검증**: `OrigAgent`/`OrigProfile`, `saveHost`, `revertHost`, `reloadSyncedConfig`(베이스 핀 고정 포함), `HostNote` 리포트 연결 및 전수 테스트.

---

## 7. 검증 계획

* **문서 보존 및 파서 왕복 (`env_test.go`, `doc_test.go`)**
  * 임의의 `map[string]string`에 대한 `ParseEnv(FormatEnv(m)) == m` 왕복 검증 및 따옴표·공백·주석 동치 확인.
  * 문법 파손(`{corrupt`, `[]`) 거부, 단일 섹션/엔트리 타입 파손(`"name": 5`, `"ssh_hosts": 123`, `"agents": {"broken": 1}`) 시 무관한 섹션·엔트리 저장 성공 및 원문 바이트 보존, 중복 키(`p2p` 포함)·미지 키·레거시 배열 에이전트·파일 삭제 시 `NodeID` 보존 검증.
* **병합 대수 성질 및 케이스 1~6 (`merge_test.go`)**
  * 무편집 항등성(`eq(ours, base)` → `theirs`), 멱등성, 서로소 경로 편집의 순서 무관 가환성 검증.
  * 에이전트·프로파일 개명+디스크 수정, 타깃 이름 중복 거부, 대칭 Edit-Wins(`Kept`/`Revived`), `Profile.ContextServers`(`nil` vs `[]` vs 집합), `Profile.Claude` 3상태, `ProjectDirs` `~`/절대경로 동치, 결정적 SSH ID 병합 테이블 테스트.
* **보안 회귀 (`secrets_test.go`)**
  * 보류 중인 `agent:claude`에 대해 (a) 동기화 전 낡은 창의 `Model` 편집 병합 저장과 (b) 동기화 후 미승인 상태의 `Model` 편집 저장 모두 보류(`secretref.ErrNotGranted`)가 유지되는지 확인하고, 명령 자체를 직접 수정한 저장은 승인되는지 확인.
* **GUI 통합 및 동기화 시점 불변성 (`configsave_test.go`, `settings_test.go`)**
  * 주요 시나리오 전부를 `reloadSyncedConfig()` 호출 유/무 두 조건으로 실행해 결과 JSON 일치 확인.
  * 미완성 `ShellEnv` 입력 중 동기화 도착 후 완성 저장 시 외부 키 보존 확인, 서로 다른 시점에 열린 다중 `model` 교차 저장 확인, 기존 PR #65 `p2p.mesh` 테스트 스위트 전체 통과 확인.
  * `go vet ./...` 및 `go test ./internal/agent/agentspec/... ./internal/dev/mcp/... ./internal/sys/secretref/... ./internal/wire/config/... ./internal/app/gui/... ./internal/app/daemon/... ./cmd/mako/...` 통과.

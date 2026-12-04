# 세션 코어(`mako-core`) 단계별 실행 가이드 및 병렬화 인덱스

상위 설계 문서: [`../session-core-plan.md`](../session-core-plan.md) · 기준 커밋: `main` @ `15313fdf` · 관련 이슈: [#76](https://github.com/ironpark/mako/issues/76)

본 디렉터리는 [`session-core-plan.md`](../session-core-plan.md)의 전체 설계를 **독립 PR로 머지 가능한 4개 Phase(Phase 0 ~ Phase 3)**로 분리하고, 각 Phase 내부(및 Phase 간 선행 준비)에서 **파일 충돌 없이 병렬로 실행 가능한 트랙(Wave)**과 **직렬 통합 지점(Sync Gate)**을 정의한다.

---

## 1. 문서 목록 및 단계별 요약

| 단계 | 실행 문서 | 선행 조건 | 내부 병렬 구조 (Waves) | 최대 동시성 | PR 산출물 요약 |
|---|---|---|---|---|---|
| **Phase 0** | [`phase-0-foundation.md`](phase-0-foundation.md) | `main` | Wave 1 (`P0-A~D` 4병렬) → Wave 2 (`P0-E` 통합) | **4 트랙** | `Detach` 프리미티브, 독립 256-bit 세션 토큰, HTTP MCP 제거(`agents.sock` 일원화), `agentcli`·`procscope`·`helper` 추출 |
| **Phase 1** | [`phase-1-core-pty-codex.md`](phase-1-core-pty-codex.md) | Phase 0 머지 | Pre-Gate (`P1-0`) → Wave 1 (`P1-A~D` 4병렬) → Wave 2 (`P1-E~F` 2병렬) → Wave 3 (`P1-G` 통합) | **4 트랙** | `cmd/mako-core`, `corewire`/`core`(`pty`·`exec`), `Session` 리플레이·체크포인트, 5단계 부팅·4상태 `intent` 복구, 배포 파이프라인 |
| **Phase 2** | [`phase-2-acp-stdio.md`](phase-2-acp-stdio.md) | Phase 1 머지 | Pre-Gate (`P2-0`) → Wave 1 (`P2-A~C` 3병렬) → Wave 2 (`P2-D` 통합) | **3 트랙** | ACP `--mode stdio` 코어(`wire_id`, `ACK_RECV`, 8 MiB 코얼레싱), `acphttp`/Unix 비파괴 `Detach` 및 재부착 |
| **Phase 3** | [`phase-3-continuity-cli-gui.md`](phase-3-continuity-cli-gui.md) | Phase 1 머지 *(Phase 2와 일부 병렬 가능)* | Pre-Gate (`P3-0` Proto) → Wave 1 (`P3-A~D` 4병렬) → Wave 2 (`P3-E` 통합) | **4 트랙** | 승인 `Retry`·`bootWatchGrace`, `ShutdownDaemon`(Rev 67), `mako daemon stop --kill-sessions`, GUI 2액션 `guardStop`, 실기 마감 |

---

## 2. 전체 의존성 및 Phase 간 선행 병렬(Lookahead) 파이프라인

기본 머지 순서는 `Phase 0 → Phase 1 → Phase 2 → Phase 3`이나, **Phase 1 머지 직후 Phase 2와 Phase 3의 상당 부분은 서로 다른 패키지를 수정하므로 동시에 착수 가능**하다. 또한 일부 독립 모듈은 앞선 Phase 후반부에 미리 브랜치 작업(Lookahead)을 시작할 수 있다.

```mermaid
flowchart LR
    subgraph P0["Phase 0: 생존 기반 정비"]
        P0W1["Wave 1 (4병렬)<br/>P0-A procscope<br/>P0-B session Detach<br/>P0-C agentcli+helper<br/>P0-D 토큰+HTTP MCP 제거"] --> P0W2["Wave 2<br/>P0-E HookMain 통합"]
    end

    subgraph P1["Phase 1: mako-core + PTY/Codex 심"]
        P1G0["Pre-Gate P1-0<br/>Codex 확인 + corewire 스텁"] --> P1W1["Wave 1 (4병렬)<br/>P1-A core+mako-core<br/>P1-B session 리플레이<br/>P1-C 빌드/릴리스/SSH<br/>P1-D sandbox+GC"]
        P1W1 --> P1W2["Wave 2 (2병렬)<br/>P1-E session-core 결합<br/>P1-F codex exec 전환"]
        P1W2 --> P1W3["Wave 3<br/>P1-G 5단계 부팅 + E2E"]
    end

    subgraph P2["Phase 2: ACP Stdio 심"]
        P2G0["Pre-Gate P2-0<br/>ACP 프레임 계약"] --> P2W1["Wave 1 (3병렬)<br/>P2-A stdio_host<br/>P2-B acp 스냅샷/전송<br/>P2-C mock ACP 에이전트"]
        P2W1 --> P2W2["Wave 2<br/>P2-D acp_bridge 통합"]
    end

    subgraph P3["Phase 3: 승인/CLI/GUI 마감"]
        P3G0["Pre-Gate P3-0<br/>Proto Rev 67 생성"] --> P3W1["Wave 1 (4병렬)<br/>P3-A approvals+live+RPC<br/>P3-B daemonctl+CLI<br/>P3-C GUI guardStop<br/>P3-D 플랫폼/실기 검증"]
        P3W1 --> P3W2["Wave 2<br/>P3-E 최종 통합 검증"]
    end

    P0W2 --> P1G0
    P1W3 --> P2G0
    P1W3 --> P3G0
    P2W2 --> P3W2
```

### Phase 간 선행 착수(Lookahead) 가능 항목
- **Phase 0 진행 중 선행 가능**: `P1-0`(실제 `codex` CLI `NonOriginatingClientName` 동시 구독 실기 검증) 및 `P1-C`의 릴리스 스크립트 초안 분석.
- **Phase 1 Wave 2~3 진행 중 선행 가능**: `P2-C`(독립 모의 ACP v1/v2 에이전트 바이너리 작성) 및 `P2-A`의 순수 코얼레싱 버퍼(`acp_coalesce.go`).
- **Phase 2와 동시 진행 가능**: `P3-0`(Proto `ShutdownDaemon` 생성), `P3-B`(`daemonctl` + `cmd/mako`), `P3-C`(GUI 2액션 `guardStop` 및 `Restart` 분리)는 `acp_bridge*.go`와 파일이 겹치지 않으므로 Phase 2와 완전 병렬 개발 가능(최종 머지만 Phase 2 이후 `P3-E`에서 합류).

---

## 3. 병렬 작업 운영 원칙 (멀티 워크트리 / 멀티 에이전트 기준)

1. **파일 소유권 독점(Disjoint File Ownership)**:
   - 동일 Wave 내 병렬 트랙은 **서로 겹치지 않는 패키지/파일 집합**만 수정한다.
   - 공유 인터페이스가 필요한 경우 반드시 **Pre-Gate(50~150 LOC 이내의 타입·시그니처 스텁 커밋)**를 먼저 고정한 뒤 각 워크트리로 분기한다.
2. **컴파일 타임 경계 상시 검증**:
   - 모든 트랙은 작업 완료 시 `go test -count=1 ./internal/sys/makoenv`를 실행해 `TestDependencyBoundaries`, `TestSysLayerBoundary`, `TestWireLayerBoundary`, `TestMeshLayerBoundary`, `TestAgentLayerBoundary`, `TestCoreMinimalTCB` 통과를 확인한다.
3. **테스트 프로세스 누수 제로**:
   - Phase 1 이후 실제 `mako-core` 코어를 띄우는 모든 테스트(`e2e/`, `internal/app/daemon`)는 `t.Cleanup`에서 반드시 `corewire.CloseAllInDir`을 호출해 `Detach` 테스트 후에도 백그라운드 `mako-core` 프로세스가 남지 않도록 보장한다.

---

## 4. 마스터 계획서 검토 시 반영된 핵심 보정 사항 요약

코드베이스(`15313fdf`) 정밀 대조를 통해 발견·반영된 10가지 핵심 보완점이 각 Phase 실행 문서에 내장되어 있다:

1. **최소 TCB(`I8`) 의존성 차단 (Phase 0 `P0-C`)**: `mako-plugin`이 참조하는 `ContributedTool` DTO를 `internal/wire/agentcli`로 분리(`internal/plugin` → `wasmtime`/`sqlite` 유입 차단)하고, `agy-sidecar`의 `agentapi send-message` 실행을 `internal/agent/registry`(`gostty`/`acp-go` 유입) 없이 `internal/agent/helper`에서 직접 수행.
2. **`TestMeshLayerBoundary` 준수 (Phase 1 `P1-0/A`, Phase 3 `P3-B`)**: 심 프레이밍·메타·제어 전용 클라이언트를 `internal/wire/corewire`에 두어 `internal/mesh/daemonctl`이 호스트 코드나 `internal/agent/...` 의존 없이 죽은 데몬의 심들에 `CLOSE`를 전송.
3. **데몬 업그레이드 시 Seatbelt 샌드박스 호환성 및 현행 해시 보존 (Phase 1 `P1-D`)**: `run/cores`·`CoreSocketDir`은 `Hidden`으로 차단하되 바이너리 전용 폴더 `run/cores/bin` 전체를 `Readable`(`ReadOnly` 하)로 허용해 업그레이드 후 `run/clip/*` 래퍼가 `mako-core-<hash2>`를 호출해도 기존 샌드박스 세션이 `EPERM`을 겪지 않도록 보정. Stage 4 GC 보존 대상은 `keepBuilds = liveBuilds ∪ {currentBuildHash}`로 고정.
4. **`d.hookBinary == ""` 인프로세스 테스트 가드 및 외부 HTTP MCP 보존 (Phase 0 `P0-D`)**: `agents.sock` 상시 오픈 시에도 `builtin.Command != ""`일 때만 내장 MCP 서버를 슬라이스에 추가하며, 사용자 외부 원격 MCP 지원을 위해 `internal/agent/claude/claude.go`의 `s.URL != ""` 분기는 유지.
5. **부팅 Stage 2 로드 순서 및 `d.sessionMu` 락 계층 분리 (Phase 1 `P1-G`)**: `workspace/projects/agentSync` 및 `projectAgents.messages.load+start`를 Stage 2(Stage 3 `reattachCores` 이전)에 배치하고, `worktreeHooks.noteOccupied`와 종료 감시 고루틴은 `d.sessionMu` 해제 직후 실행.
6. **`e2e/` 테스트 정리 훅 및 시크릿 단언 갱신 (Phase 1 `P1-G`)**: `e2e/helpers_test.go` `cleanup()`에 `corewire.CloseAllInDir`을 추가하고 `e2e/secrets_e2e_test.go:268`의 `makod` 하드코딩 단언을 `mako-core-` 호환으로 갱신.
7. **`approvals.ask` 분리 경합 및 `watchingQuestions` 유예 (Phase 3 `P3-A`)**: `<-s.Done()` 분기에서도 `s.Detached()`이면 `hookReply{Retry: true}`를 반환하고, `bootWatchGrace`(10초)를 `watchingSession`과 `watchingQuestions` 양쪽에 적용.
8. **Windows `.cmd` 배치 에이전트 스폰 통일 (Phase 0 `P0-A`, Phase 1 `P1-A`, Phase 2 `P2-A`)**: `ComSpec` 래핑(`commandLine` + `envBlock`)을 `procscope` 공용 유틸로 추출해 Windows `pty`/`exec`/`stdio` 3모드 모두 npm `.cmd` 에이전트를 실행 가능하게 보장.
9. **GUI `Restart`와 `Stop` UX 분리 (Phase 3 `P3-C`)**: 세션을 보존하는 `Restart` 버튼에서는 파괴적 확인 모달을 제거하고, `Stop` 버튼에만 2액션(`데몬만 중지` / `모든 세션 종료 후 중지`) 모달 적용.
10. **모바일/프로토콜 빌드 동기화 (Phase 3 `P3-0/E`)**: `make proto` 시 Android 코드 생성 및 `app/mobile` (`GOWORK=off`) 검증 포함.

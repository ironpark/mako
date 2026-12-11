# Plan (v1): 내장 `tsnet` 모드 — `#108` (Embedded Tailnet)

> **상태**: v1 초안 (설계 검토 전)
> **기준 커밋**: `main` @ `2e622447`
> **대상 이슈**: `#108` 중 "Evaluate an optional embedded `tsnet` mode (including custom control URLs such as Headscale)"
> **원칙**: `AGENTS.md` 준수 — 근본 원인 해결, 더 나은 설계를 위한 breaking change 수용, 관용적 Go, 기술 부채 해소, 의미 있는 동작 검증 및 Fuzz 테스트.

---

## 0. 요약

`makod`가 호스트의 `tailscaled` 없이 `tailscale.com/tsnet`으로 직접 tailnet(Tailscale 또는 Headscale)에 노드로 참여하고, 그 위에서 피어를 찾아 IVNP 링크를 맺는다.

핵심 결정은 세 가지다.

1. **tailnet을 `lan`에서 분리해 독립 IVNP direct network `"tailnet"`으로 만든다.** 지금은 Tailscale CGNAT 주소가 `lan` 네트워크에 섞여 있다. tsnet은 OS 인터페이스가 없는 userspace netstack이라 `lan`(OS 소켓)에 넣을 수 없다. system 모드와 embedded 모드가 서로 링크되려면 같은 네트워크를 공유해야 한다.
2. **IVNP에 소켓 런타임 주입 API를 추가한다 (upstream `gosuda.org/ivnp`).** 내부에는 가상 소켓을 허용하는 `SocketRuntime` 인터페이스가 이미 있다. 공개 API는 `WithSocketControl`(OS 소켓 hook)만 노출한다.
3. **system/embedded 두 모드를 `tailnet.Node` 하나로 추상화한다.** 둘 다 Tailscale LocalAPI(`client/local`)로 상태·WhoIs를 얻는다. 차이는 LocalClient와 소켓 런타임을 어디서 얻느냐뿐이다. 이 과정에서 `tailscale` CLI exec 의존(`tailscale status --json`, macOS 앱 경로 하드코딩)이 사라진다.

---

## 1. 현재 구조와 제약

| 영역 | 현재 동작 | 위치 |
|---|---|---|
| 피어 탐색 | `tailscale status --json` CLI를 exec하고 MagicDNS 이름을 얻는다. 없으면 macOS 앱 내부 CLI 경로를 쓴다. | `internal/mesh/discovery/tailscale.go:177`, `:224` |
| 프로브 | 각 호스트 `:4243`에 TLS(ALPN `mako-probe/1`)로 OS 소켓 dial을 하고 b32 + `lan` RouterInfo를 받는다. | `internal/mesh/p2p/probe.go:198`, `:274` |
| 프로브 서버 | `lan` VTLS의 `FallbackAddr`로 loopback 프로브 서버를 연결한다. | `internal/mesh/p2p/host.go:843-852` |
| 광고 주소 | OS 인터페이스를 스캔해 1차 LAN IP와 Tailscale CGNAT IP를 고르고 `lan` RouterInfo에 넣는다. | `host.go:1201`, `:1235` `selectLANAddrs` |
| 입장 제어 | `lan` admission이 RFC1918 또는 CGNAT(100.64/10)이면 허용한다. | `host.go:1428` `lanPeerAdmission` |
| 프로브 검증 | RFC1918 ↔ CGNAT "dual-homed partner"를 1개까지 허용하는 특수 규칙이 있다. | `probe.go:327`, `:373`, `:418` |
| 설정 | `discovery.tailscale bool`, `discovery.tailnet_hosts []string` | `internal/wire/config/config.go:509-517` |
| GUI | Tailscale 스위치와 Tailnet hosts 입력 | `internal/app/gui/settings.go:640-647`, `host.go:51` |
| 모바일 | 같은 `discovery.Tailscale` 백엔드를 사용한다. | `internal/app/mobiled/discovery.go:55` |

**IVNP 제약 (v0.14.1)**
- 공개 API로 소켓에 개입할 방법은 `WithSocketControl(SocketControlFunc)`(`networks.go:611`)뿐이다. 이 함수는 `net.Dialer.Control`/`net.ListenConfig.Control` hook이라 **실제 OS 소켓을 전제**한다.
- 내부에는 이미 `router.SocketRuntime{ListenStream, DialStream, ListenUDP}`(`dataplane/internal/router/network.go:28`)가 있다. 주석에는 "Implementations may return virtual sockets"라고 적혀 있다. 공개 옵션으로 노출되지 않았을 뿐이다.

**결론:** tsnet 소켓(`tsnet.Server.Listen/Dial/ListenPacket`)은 gVisor netstack의 가상 소켓이다. 지금 구조로는 IVNP에 연결할 수 없다.

---

## 2. 설계 결정

### D1. `"tailnet"`을 독립 IVNP direct network로 분리한다

- 새 네트워크는 `tailnetNetworkName = "tailnet"`, `tailnetNetworkID = 110`(값은 IVNP 쪽과 협의), 포트는 `portTailnet = 4246`이다.
- `migrationDomainName("device-mesh")`에 합류시켜 `lan` ↔ `tailnet` ↔ 메시 ↔ `ivnp_net` 사이 스트림 로밍을 유지한다.
- **두 모드 모두** 이 네트워크를 쓴다.
  - system 모드: native 소켓 런타임을 쓰고, 바인드 주소는 LocalAPI가 알려주는 자기 Tailscale IP(`Self.TailscaleIPs`)의 `:4246`이다.
  - embedded 모드: tsnet 소켓 런타임을 쓰고 `:4246`에서 listen한다.
- **`lan`에서 Tailscale 특수 처리를 모두 제거한다.** 대상은 `selectLANAddrs`의 CGNAT 분기, `lanLastTailscale`, admission의 `isCGNAT`, 프로브의 dual-homed partner 규칙이다. 이후 `lan`은 물리 LAN만 담당한다.

**기각한 대안**
- *embedded 모드만 `lan`과 같은 netID를 쓰는 방식*: 이렇게 하면 `lan` RouterInfo에 tsnet으로만 닿는 100.x 주소가 섞인다. 상대가 OS 소켓으로 dial하면 경로가 엉킨다. 호스트에 다른 tailnet의 `tailscaled`가 있으면 엉뚱한 노드로 갈 수도 있다. 한 라우터 안에 같은 netID 네트워크가 둘 생기는 문제도 있다.
- *loopback 포트 포워딩 프록시*: 인바운드는 tsnet 리스너를 `127.0.0.1:lan포트`로 중계할 수 있다. 하지만 IVNP가 직접 하는 아웃바운드 dial은 가로챌 수 없다. `RemoteAddr` 기반 admission도 전부 loopback으로 바뀐다. 근본 해결이 아닌 우회라서 기각한다.

**Breaking:** 구버전 노드는 Tailscale 경로를 `lan`으로, 신버전 노드는 `tailnet`으로 다닌다. 따라서 업그레이드 과도기에 혼합 버전끼리는 tailnet 직결이 끊기고 `ivnp_net` 오버레이로 떨어진다. 연결 자체는 유지되므로 수용한다. 릴리스 노트에 명시한다.

### D2. upstream IVNP: `WithSocketRuntime`

`gosuda.org/ivnp`에 다음을 추가한다.

```go
// 공개 타입 재노출
type SocketRuntime = router.SocketRuntime
type UDPSocket     = router.UDPSocket
type SocketEndpoint = router.Endpoint

// WithSocketRuntime은 네트워크가 여는 IP 소켓을 rt로 공급한다.
// WithSocketControl과 동시에 쓸 수 없고, 런타임이 다른 네트워크끼리는
// 포트를 공유할 수 없다 (shared port/port group 검증을 런타임 토큰 기준으로 확장).
func WithSocketRuntime(rt SocketRuntime) NetworkOption
```

- `networks.go:1519` 부근 `runtimesByToken` 로직을 "SocketControl → native runtime 생성"과 "주입된 runtime 그대로 사용"의 두 갈래로 일반화한다.
- AutoNAT, reseed, NAT-PMP는 direct network(`WithDisableReseed`)라 해당하지 않는다. 주입 런타임에서는 `WithAutoNAT`를 거부한다.
- upstream 테스트: in-memory 가상 런타임(`net.Pipe` 기반 리스너)으로 두 라우터를 링크하는 example test를 추가한다.

### D3. `tailnet.Node`: 두 모드의 단일 추상화

새 패키지 `internal/mesh/tailnet`.

```go
// Node는 이 데몬이 tailnet에 서 있는 자리다: system tailscaled를 빌리거나
// tsnet으로 직접 선다.
type Node interface {
	// Status는 자기 IP/이름과 온라인 피어 목록 (LocalAPI Status에서).
	Status(ctx context.Context) (*Status, error)
	// WhoIs는 tailnet 주소의 노드·사용자 신원. LocalAPI가 없으면 ErrNoLocalAPI.
	WhoIs(ctx context.Context, addr netip.AddrPort) (*Identity, error)
	// Runtime은 "tailnet" IVNP 네트워크의 소켓 런타임.
	Runtime() ivnp.SocketRuntime
	// Dial은 프로브용 TCP dial.
	Dial(ctx context.Context, network, addr string) (net.Conn, error)
	// Watch는 상태 변화(로그인 필요, IP 변경, Running)를 알린다.
	Watch(ctx context.Context) <-chan State
	Close() error
}
```

| | `SystemNode` (`system.go`) | `EmbeddedNode` (`embedded.go`) |
|---|---|---|
| LocalClient | `local.Client{}` (시스템 tailscaled 소켓, macOS 앱 포함) | `tsnet.Server.LocalClient()` |
| Runtime | native `net.Dialer`/`ListenConfig`, 자기 Tailscale IP에 바인드 | `tsnet.Server.Listen`/`Dial`/`ListenPacket` |
| LocalAPI 없음 | 모바일, 권한 없음 → `Status`는 설정의 `hosts`만, `WhoIs`는 `ErrNoLocalAPI` | 해당 없음 |
| IP 변경 | 기존 netwatch(`OnNetworkChange`) + IPN bus | IPN bus (`WatchIPNBus`) |

- `discovery.Tailscale`의 CLI exec, `safeexec.StartGate`, `macTailscale` 경로, `status --json` 수동 파싱을 **제거**하고 타입이 있는 LocalAPI로 대체한다.
- 프로브와 discovery의 dial hook을 `SocketControl func(...)`에서 `Dial func(ctx, network, addr) (net.Conn, error)`로 일반화한다. Android `bindSocket`(native Dialer + Control)과 tsnet Dial을 같은 시그니처로 받을 수 있다.

### D4. 탐색과 프로브

- `discovery.Tailscale` 대신 `discovery.Tailnet{Node tailnet.Node, Hosts []string, Port: portTailnet}`를 쓴다.
  - `Hosts`가 비어 있으면 `Node.Status()`의 온라인 피어(MagicDNS 이름, 없으면 첫 IP)를 쓴다.
  - 프로브는 `Node.Dial`로 보낸다. 프로브 서버는 `"tailnet"` VTLS의 `FallbackAddr`에 연결한다(현재 `lan`과 같은 방식).
  - 프로브 응답의 RouterInfo는 `lan`이 아니라 **`tailnet` 네트워크의 RouterInfo**다. 응답 payload에 `network` 필드를 추가하고 `ImportTailnetRouterInfo`로 가져온다.
- 프로브 검증: tailnet RouterInfo의 광고 주소는 CGNAT(100.64/10) 또는 Tailscale ULA(`fd7a:115c:a1e0::/48`)만 허용한다. LocalAPI가 있으면 `WhoIs(probedIP)`가 성공해야 한다.

### D5. 입장 제어 (admission)

- `"tailnet"` 네트워크의 `WithPeerAdmission`:
  1. `RemoteAddr`가 tailnet 주소 대역이어야 한다.
  2. LocalAPI가 있으면 `WhoIs`가 성공해야 한다(tailnet에 실재하는 노드). `tailnet.allow`가 설정돼 있으면 로그인 이름이나 태그가 거기 맞아야 한다.
- **권한의 근거는 여전히 IVNP trust(키, `trust.go`)다.** tailnet admission은 네트워크 계층 게이트일 뿐이다. 회사 tailnet처럼 공유된 tailnet에서도 키 신뢰가 없으면 control 스트림 이상으로 진행하지 못한다.
- 기본값: `allow`가 비어 있으면 WhoIs가 성공한 모든 노드를 허용한다(tailnet ACL이 이미 1차 필터 역할을 한다).

### D6. 설정 (breaking)

`discovery.tailscale` / `discovery.tailnet_hosts`를 없애고 최상위 `tailnet` 블록으로 옮긴다.

```jsonc
"tailnet": {
  "mode": "system",                 // "off" | "system" | "embedded" (기본 "system")
  "hosts": [],                      // 명시 프로브 목록, 빈 값이면 LocalAPI 피어 목록
  "allow": [],                      // 선택: 로그인 이름 또는 "tag:mako" 형식
  // embedded 전용
  "control_url": "",                // 빈 값이면 Tailscale 기본, Headscale은 URL 지정
  "hostname": "",                   // 빈 값이면 "mako-<name>" (MagicDNS 충돌 회피)
  "auth_key": "keychain://mako/tailnet",  // secretref만 허용, 평문은 로드 시 거부
  "ephemeral": false,
  "advertise_tags": []
}
```

- **마이그레이션** (`config.Load`): `discovery.tailscale: true`는 `mode: "system"`, `false`는 `"off"`로 바꾼다. `tailnet_hosts`는 `hosts`로 옮긴다. 다음 저장 때 옛 키를 지운다. 기존 `Relays` 레거시 처리와 같은 패턴을 따른다.
- `auth_key`: `secretref.IsRef`만 허용한다. 첫 로그인에만 필요하고 이후에는 state 디렉터리의 노드 키로 재접속한다. `ephemeral: true`면 매 시작마다 필요하다.
- **노드 로컬 설정이다.** 피어 sync로 복제하지 않는다(현재 P2P·Discovery와 같다).
- 머지와 재시작 판정: `MergeDiscovery`에서 Tailscale 필드를 빼고 `MergeTailnet`/`SameTailnet`을 추가한다. `SameP2P`와 같은 방식으로 tailnet 변경 시 IVNP 호스트를 재시작한다.
- 모바일(`mobiled`)은 우선 `off` | `system`(hosts 명시, LocalAPI 없음)만 지원한다. embedded는 거부한다.

### D7. 상태 디렉터리와 수명주기

- tsnet `Dir`: `<config dir>/tsnet/` (0700). 노드 개인키가 들어 있으므로 백업·동기화·로그에서 제외한다.
  - `MAKO_HOME`별로 독립 노드가 된다. 그래서 #108의 다른 축인 **Login Server 모드(사용자별 `makod`)**와 자연스럽게 맞물린다. 사용자마다 자기 tailnet 노드를 가진다.
- 데몬 시작 순서: `tailnet.Node` 생성과 `tsnet.Server.Start()`(비블로킹)를 먼저 하고 `p2p.New(cfg.Tailnet = node)`를 호출한다.
  - 로그인 대기 중에도 데몬 시작을 막지 않는다. Listen은 Up 이전에도 등록되고, Dial 실패는 IVNP 재시도에 맡긴다.
- 로그: tsnet `Logf`는 버리고, `UserLogf`는 `d.log` Debug로 보낸다.
- 종료: `Host.Close()` 다음에 `Node.Close()`를 호출한다.

### D8. 로그인 UX와 상태 노출

- 프로토콜: `TailnetStatus { mode, state(NeedsLogin|Starting|Running|Error), login_url, self{name, ips}, peers_online, error }`
  - NodeState에 싣거나 전용 RPC로 노출한다. IPN bus 변화를 push한다.
- GUI 설정: Tailscale 스위치 대신 모드 선택(off/system/embedded)을 둔다. embedded일 때는 control URL, hostname, auth key 참조 입력과 **상태·로그인 버튼**(`login_url` 열기)을 보여준다. `i18n/ko.go`에 번역을 추가한다.
- CLI: `mako tailnet status | login | logout`. `logout`은 `tsnet` 디렉터리를 지우고 LocalAPI로 로그아웃한다.

### D9. 의존성과 바이너리

- `tailscale.com`(BSD-3)은 gVisor netstack과 wireguard-go를 끌어오는 큰 의존성이다. 그래서 **`makod`만 링크**하고 `mako-gui`/`mako`/`mako-core`에는 링크하지 않는다.
  - 지금 GUI가 데몬 패키지를 어떻게 import하는지 확인해야 한다.
  - `internal/sys/makoenv/depgraph_test.go` 같은 의존 그래프 가드를 추가해 `tailscale.com`이 GUI 바이너리에 새지 않도록 막는다.
- Phase 0에서 `makod` 바이너리 증가량과 RSS(idle과 링크 시)를 측정해 기록한다.

### D10. 전송 계층 범위

- 1차: `"tailnet"` 네트워크는 **VTLS(TCP)만** 쓴다. tsnet `Listen("tcp")`/`Dial`만으로 충분하다.
- 2차: VQUIC. tsnet `ListenPacket`(gonet UDP)을 IVNP `UDPSocket`(`ReadFromUDPAddrPort`, `ReadMsgUDPAddrPort` 등 6개 메서드)으로 감싸는 어댑터가 필요하다. WireGuard 위에 QUIC을 한 겹 더 얹는 비용 대비 이득을 측정한 뒤 결정한다.

---

## 3. 단계별 PR

| PR | 범위 | 단독 가치 |
|---|---|---|
| **PR-T0** (upstream `ivnp`) | `WithSocketRuntime` 및 공개 타입 재노출, 가상 런타임 example test → `ivnp` 새 릴리스 | 전제 조건 |
| **PR-T1** `refactor/tailnet-network` | `internal/mesh/tailnet` 패키지 + `SystemNode`(LocalAPI), `"tailnet"` IVNP 네트워크(native 런타임), `discovery.Tailnet`, `lan`에서 CGNAT 제거, 설정 breaking 및 마이그레이션, GUI 모드 선택 | CLI exec 제거, WhoIs 기반 admission, `lan`/tailnet 책임 분리 |
| **PR-T2** `feat/108-embedded-tsnet` | `EmbeddedNode`(tsnet, TCP만), state 디렉터리, `auth_key` secretref, `control_url`(Headscale), 상태 노출 및 로그인 UX(GUI/CLI), depgraph 가드 | 이슈 목표 달성 |
| **PR-T3** (선택) | VQUIC용 UDP 어댑터, AHP 리스너를 tsnet으로 노출, `ephemeral`·태그 고도화 | 성능·편의 |

---

## 4. 테스트 전략

- **실동작 통합 테스트 (PR-T2):** `tailscale.com/tstest/integration/testcontrol`로 in-process 컨트롤 서버를 띄운다. 그 위에 `EmbeddedNode` 두 개를 만들고 각각 `p2p.Host`를 붙인다(tailnet 네트워크만 켜기). 다음을 검증한다.
  - 프로브 → RouterInfo import → control 링크 → 스트림 왕복
  - tailnet 밖 주소의 admission 거부
  - `allow` 불일치 노드 거부
  - 로그인 전에 시작한 데몬이 `Running` 전환 후 자동 링크되는지
- **system 모드 (PR-T1):** `tailnet.Node` fake로 Status, WhoIs, 런타임을 주입해 discovery·admission을 검증한다. LocalAPI가 없을 때 `hosts` 경로로 떨어지는지도 확인한다.
- **회귀:** `lan` admission이 CGNAT 주소를 더 이상 받지 않는지 확인한다. 기존 Tailscale 관련 `probe`/`host` 테스트는 `tailnet` 쪽으로 옮기고, 의미가 사라진 dual-homed 테스트는 삭제한다.
- **Fuzz:**
  - `tailnet` 설정 마이그레이션과 3-way 머지. 기존 `merge_fuzz_test.go` 패턴을 따르고, 불변식은 마이그레이션 멱등성과 평문 `auth_key`가 절대 통과하지 않는 것이다.
  - 프로브 payload의 `network` 필드와 RouterInfo 광고 주소 검증.
  - (PR-T3) UDP 어댑터의 주소 변환.
- **혼합 버전:** `internal/e2e`에서 구버전 lan-over-Tailscale 노드와 신버전 노드 사이 링크가 `ivnp_net`으로 폴백되는지 확인한다(가능한 범위에서).

---

## 5. 위험과 미결정 사항

1. **upstream 수용:** PR-T0가 머지되지 않으면 PR-T2를 진행할 수 없다. PR-T1은 native 런타임만 쓰므로 PR-T0 없이도 진행할 수 있다.
2. **netID/포트 할당:** `110`/`4246`은 가칭이다. IVNP 쪽 netID 레지스트리와 충돌하지 않는지 확인해야 한다.
3. **혼합 버전 과도기:** tailnet 직결이 `ivnp_net`으로 폴백되면서 지연과 대역폭이 나빠진다. 릴리스 노트에 안내한다.
4. **같은 머신에서 system과 embedded 공존:** 모드는 enum이라 한 데몬은 하나만 쓴다. 다만 같은 tailnet에 호스트 노드와 mako 노드가 둘 다 보인다. 기본 hostname을 `mako-<name>`으로 두어 MagicDNS 충돌을 피한다.
5. **Headscale 호환성:** tsnet `ControlURL`은 지원된다. 다만 ephemeral과 태그 정책은 Headscale 버전마다 다르므로 문서에 최소 버전을 명시한다.
6. **공유 tailnet 기본 정책:** `allow`가 비면 모두 허용한다. 신뢰는 키가 담당하므로 안전하다. 그래도 회사 tailnet에서 DoS 표면(미인증 control 피어, 기존 `maxUnauthControlPeers=64`)이 넓어지는 점은 감안해야 한다.
7. **바이너리와 메모리 증가:** Phase 0 측정 결과에 따라 빌드 태그(`mako_tsnet`)로 옵트인할지 재검토한다.

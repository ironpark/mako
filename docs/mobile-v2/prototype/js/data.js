/*
 * The prototype's world: a mesh of computers, the projects on them, and the
 * sessions in those projects. Nothing here is fetched; sim.js moves it.
 *
 * Shapes follow the protocol's nouns (node, project, session, status) so a
 * native port can put the real stores behind the same screens.
 */
(function () {
  // routes, best first: one the phone is let in by has a link of its own; the
  // others are reached through one that is (via), and take that one's link.
  const nodes = [
    { id: "ultra", name: "Ultra", kind: "desktop", os: "macOS 27", online: true, cpu: 38, mem: 61, routes: [{ hops: 1, link: "direct", label: "같은 Wi-Fi", ping: 4 }] },
    { id: "mbp", name: "MacBook Pro", kind: "laptop", os: "macOS 27", online: true, cpu: 12, mem: 44, routes: [{ hops: 1, link: "direct", label: "Tailscale 직접", ping: 21 }] },
    { id: "forge", name: "forge", kind: "server", os: "Ubuntu 26.04", online: true, cpu: 74, mem: 58, routes: [{ hops: 1, link: "overlay", label: "IVNP 오버레이", ping: 86 }] },
    { id: "nas", name: "nas-attic", kind: "server", os: "Debian 13", online: true, cpu: 9, mem: 33, routes: [{ hops: 2, via: "forge", ping: 97 }, { hops: 2, via: "ultra", ping: 142 }] },
    { id: "kiln", name: "kiln", kind: "server", os: "Ubuntu 26.04", online: true, cpu: 88, mem: 47, routes: [{ hops: 3, via: "forge", ping: 131 }] },
  ];

  const spaces = [
    { id: "personal", name: "개인" },
    { id: "work", name: "회사" },
  ];

  // A project is the folders put together in it; most have one. `at` is where
  // each folder is on which computer, `work` the branch its changes are on.
  const projects = [
    { id: "mako", space: "personal", name: "mako", glyph: "M", color: "#7fd6b4", pinned: true, giveDirs: true, roots: [
      { id: "mako", label: "mako", color: "#7fd6b4", remote: "github.com/ironpark/mako", branch: "main", work: "mobile-v2", at: { ultra: "~/src/mako", mbp: "~/dev/mako", forge: "~/src/mako" } },
      { id: "ggui", label: "ggui", color: "#6ba9f8", remote: "github.com/ironpark/ggui", branch: "main", work: "layout-cache", at: { ultra: "~/src/ggui", mbp: "~/dev/ggui" } },
    ] },
    { id: "homun", space: "personal", name: "homun", glyph: "H", color: "#b095ff", pinned: true, giveDirs: false, roots: [
      { id: "homun-api", label: "api", color: "#b095ff", remote: "github.com/ironpark/homun-api", branch: "main", work: "feat/webhook-retry", at: { forge: "~/src/homun-api" } },
      { id: "homun-web", label: "web", color: "#f08bb4", remote: "github.com/ironpark/homun-web", branch: "main", work: "copy/pay-failed", at: { nas: "/srv/homun-web", mbp: "~/dev/homun-web" } },
    ] },
    { id: "ivnp", space: "personal", name: "ivnp", glyph: "I", color: "#6ba9f8", pinned: false, roots: [{ id: "ivnp", label: "ivnp", color: "#6ba9f8", remote: "github.com/ironpark/ivnp", branch: "main", at: { kiln: "~/src/ivnp", ultra: "~/src/ivnp" } }] },
    { id: "blog", space: "personal", name: "ironpark.dev", glyph: "I", color: "#d9b450", pinned: false, roots: [{ id: "blog", label: "ironpark.dev", color: "#d9b450", remote: "", branch: "main", work: "draft/mesh-post", at: { mbp: "~/Sites/ironpark.dev" } }] },
    { id: "dotfiles", space: "personal", name: "dotfiles", glyph: "D", color: "#b4b4bb", pinned: false, roots: [{ id: "dotfiles", label: "dotfiles", color: "#b4b4bb", remote: "github.com/ironpark/dotfiles", branch: "main", at: { ultra: "~/.dotfiles", mbp: "~/.dotfiles" } }] },
    { id: "atlas", space: "work", name: "atlas-api", glyph: "A", color: "#e08a5f", pinned: true, roots: [{ id: "atlas", label: "atlas-api", color: "#e08a5f", remote: "git.atlas.example/api", branch: "main", work: "release/4.2", at: { forge: "~/work/atlas-api" } }] },
  ];

  /*
   * status — what a row shows, most urgent first:
   *   approval | question | plan | error   → "needs you"
   *   working | compacting                 → "working"
   *   unread | merged                      → "finished, unseen"
   *   idle | asleep | ended                → "at rest"
   */
  const sessions = [
    {
      id: "s1", root: "mako", node: "ultra", agent: "claude", model: "Opus", effort: "high", mode: "편집 수락",
      name: "모바일 v2 프로토타입", status: "working", pinned: true, branch: "mobile-v2", worktree: true,
      activity: { tool: "Edit", arg: "ui/ChatView.kt" }, progress: { done: 3, total: 5, mins: 12 },
      last: "승인 독을 컴포저 위로 옮기는 중이에요.", time: "방금", ctx: 42, changes: 7, cost: "$1.84",
      goal: "승인 카드를 엄지 영역으로 옮기고 스와이프 제스처 붙이기",
      subagents: [
        { name: "explore-chatview", status: "working", activity: "Grep · ApprovalStrip" },
        { name: "explore-motion", status: "working", activity: "Read · Motion.kt" },
        { name: "test-runner", status: "done", activity: "테스트 214개 통과" },
      ],
    },
    {
      id: "s2", root: "mako", node: "forge", agent: "codex", model: "gpt-5.2-codex", effort: "medium", mode: "묻고 실행",
      name: "tsnet 폴백 리팩터", status: "approval", branch: "tsnet-fallback", worktree: true,
      last: "경합 조건 테스트를 돌려 확인하려고 합니다.", time: "2분", ctx: 67, changes: 4, waitingSince: "2분 전",
      pending: {
        kind: "approval", tool: "Bash", level: "light", riskLabel: "명령 실행",
        facts: [{ text: "테스트만 돌리고 파일은 바꾸지 않아요" }, { text: "네트워크를 쓰지 않아요" }],
        rule: "go test", streak: 11,
        title: "명령을 실행해도 될까요?",
        detail: "go test ./internal/mesh/... -race -count=1 \\\n  -run 'TestFallback|TestDialOrder'",
        why: "폴백 순서를 바꾼 뒤 경합 조건이 없는지 확인합니다.",
        cwd: "~/src/mako (tsnet-fallback)",
        always: ["이 세션에서 go test 항상 허용", "이 프로젝트에서 go test 항상 허용"],
      },
    },
    {
      id: "s3", root: "mako", node: "mbp", agent: "claude", model: "Sonnet", effort: "medium", mode: "편집 수락",
      name: "릴리스 노트 v0.38", status: "unread", branch: "main",
      last: "CHANGELOG에 v0.38.0 항목을 정리했어요. 깨지는 변경 2건을 맨 위에 뒀습니다.", time: "14분", ctx: 18, changes: 1,
      outcome: {
        title: "v0.38 릴리스 노트를 썼어요", text: "커밋 63개를 읽고 항목 18개로 묶었습니다. 깨지는 변경 2건은 맨 위에 있어요.",
        evidence: [{ e: "ok", text: "커밋 63개와 대조", meta: "빠짐 없음" }, { e: "ok", text: "CHANGELOG.md", meta: "+42 −0" }, { e: "open", text: "마이그레이션 예제는 실행해 보지 않았어요" }],
        next: [{ do: "review", label: "변경 보기" }],
      },
    },
    {
      id: "s4", root: "mako", node: "ultra", agent: "shell", model: "zsh", mode: "",
      name: "make dev", status: "idle", branch: "main", last: "listening on :4300", time: "1시간", ctx: 0, changes: 0,
    },
    {
      id: "s5", root: "homun-api", node: "forge", agent: "claude", model: "Opus", effort: "high", mode: "계획",
      name: "결제 웹훅 재시도", status: "question", branch: "feat/webhook-retry", waitingSince: "6분 전",
      last: "재시도 정책을 정해 주세요.", time: "6분", ctx: 51, changes: 3,
      pending: {
        kind: "question", title: "재시도 간격은 어떻게 할까요?",
        detail: "지금은 실패한 웹훅을 즉시 한 번만 다시 보냅니다. 결제 대행사 문서는 최대 24시간 재시도를 권장해요.",
        options: [
          { id: "a", label: "지수 백오프", hint: "1분 → 5분 → 30분 → 2시간 → 6시간" },
          { id: "b", label: "고정 간격", hint: "15분마다, 최대 8회" },
          { id: "c", label: "대행사 권장값 그대로", hint: "문서의 표를 그대로 구현" },
        ],
      },
    },
    {
      id: "s6", root: "homun-api", node: "forge", agent: "codex", model: "gpt-5.2-codex", effort: "high", mode: "자동",
      name: "CI 실패 자동 수정", status: "working", branch: "fix/ci-flaky", worktree: true, routine: "CI 실패 시",
      activity: { tool: "Bash", arg: "pnpm test --filter webhook" }, progress: { done: 1, total: 4, mins: 23 },
      last: "flaky 테스트 3개를 격리하는 중.", time: "방금", ctx: 33, changes: 2,
      subagents: [{ name: "bisect", status: "working", activity: "git bisect · 4/7" }],
    },
    {
      id: "s7", root: "ggui", node: "ultra", agent: "claude", model: "Opus", effort: "high", mode: "계획",
      name: "레이아웃 캐시 설계", status: "plan", branch: "layout-cache", waitingSince: "18분 전",
      last: "계획을 검토해 주세요.", time: "18분", ctx: 29, changes: 0,
      pending: {
        kind: "plan", title: "계획이 준비됐어요",
        steps: [
          "측정 결과를 노드 해시로 캐시 (LRU 2,048)",
          "더티 플래그를 부모로 전파해 부분 무효화",
          "벤치마크: 1만 노드 트리에서 재배치 시간 비교",
          "기존 `MeasureAll` 경로 제거 (깨지는 변경)",
        ],
        detail: "파일 6개 수정 · 예상 40분",
      },
    },
    {
      id: "s8", root: "ggui", node: "ultra", agent: "codex", model: "gpt-5.2-codex", effort: "medium", mode: "편집 수락",
      name: "텍스트 줄바꿈 버그 #412", status: "merged", branch: "fix/412-wrap", pr: "#418",
      last: "PR #418이 병합됐어요. 이 세션은 정리해도 됩니다.", time: "38분", ctx: 44, changes: 0,
      outcome: {
        title: "줄바꿈 버그를 고쳐 병합했어요", text: "한글과 이모지가 섞인 줄에서 폭을 두 번 더하던 문제였습니다.",
        evidence: [{ e: "ok", text: "재현 테스트 추가", meta: "6개" }, { e: "ok", text: "전체 테스트 통과", meta: "1,204개" }, { e: "ok", text: "PR #418 병합됨", meta: "main" }],
        next: [{ do: "tidy", label: "세션 정리" }],
      },
    },
    {
      id: "s14", root: "homun-api", node: "forge", agent: "claude", model: "Opus", effort: "medium", mode: "편집 수락",
      name: "웹훅 서명 검증", status: "unread", branch: "feat/webhook-sig", worktree: true,
      last: "서명 검증을 넣었어요. 오래된 테스트 2개는 실패한 채로 남겼습니다.", time: "52분", ctx: 48, changes: 5,
      outcome: {
        title: "서명 검증은 됐고, 테스트 2개가 남았어요", text: "실패한 테스트는 서명이 없는 옛 요청을 허용한다고 가정합니다. 어느 쪽이 맞는지 몰라 고치지 않았어요.",
        evidence: [{ e: "ok", text: "새 테스트 통과", meta: "12개" }, { e: "fail", text: "기존 테스트 실패", meta: "2개" }, { e: "open", text: "실제 대행사 요청으로는 확인하지 못했어요" }],
        next: [{ do: "fix", label: "테스트도 고치기" }, { do: "review", label: "변경 보기" }],
      },
    },
    {
      id: "s9", root: "blog", node: "mbp", agent: "claude", model: "Sonnet", effort: "low", mode: "편집 수락",
      name: "메시 네트워크 글 초안", status: "error", branch: "draft/mesh-post", waitingSince: "41분 전",
      last: "로그인이 만료되어 멈췄어요.", time: "41분", ctx: 22, changes: 1,
      pending: { kind: "error", title: "Claude 로그인이 만료됐어요", detail: "MacBook Pro에서 다시 로그인하면 이어서 진행합니다.", command: "claude /login" },
    },
    {
      id: "s10", root: "dotfiles", node: "mbp", agent: "claude", model: "Haiku", effort: "low", mode: "편집 수락",
      name: "zsh 시작 시간 줄이기", status: "asleep", branch: "main",
      last: "compinit 캐시로 380ms → 95ms.", time: "어제", ctx: 12, changes: 0,
    },
    {
      id: "s11", root: "atlas", node: "forge", agent: "claude", model: "Opus", effort: "high", mode: "묻고 실행",
      name: "4.2 마이그레이션 검증", status: "compacting", branch: "release/4.2",
      activity: { tool: "압축", arg: "컨텍스트 정리 중" }, progress: { done: 6, total: 9, mins: 31 },
      last: "스키마 차이를 표로 정리하고 있어요.", time: "방금", ctx: 96, changes: 5,
    },
    {
      id: "s12", root: "atlas", node: "forge", agent: "agy", model: "Gemini 3", effort: "medium", mode: "자동",
      name: "OpenAPI 문서 동기화", status: "unread", branch: "docs/openapi",
      last: "엔드포인트 14개의 예시 응답을 갱신했습니다.", time: "1시간", ctx: 37, changes: 3,
      outcome: {
        title: "API 문서를 코드와 맞췄어요", text: "엔드포인트 14개의 예시 응답을 실제 응답으로 바꿨습니다.",
        evidence: [{ e: "ok", text: "스키마 검사 통과", meta: "14개" }, { e: "open", text: "스테이징 응답 기준이에요" }],
        next: [{ do: "pr", label: "PR 열기" }, { do: "review", label: "변경 보기" }],
      },
    },
    {
      id: "s13", root: "ivnp", node: "kiln", agent: "opencode", model: "Qwen3-Coder", effort: "", mode: "자동",
      name: "주소 파서 퍼즈", status: "working", branch: "fuzz/addr", worktree: true,
      activity: { tool: "Bash", arg: "go test -fuzz=FuzzParseAddr" }, progress: { done: 2, total: 3, mins: 44 },
      last: "입력 180만 개까지 문제가 없었어요.", time: "방금", ctx: 9, changes: 0,
    },
    {
      id: "s15", root: "homun-web", node: "nas", agent: "claude", model: "Sonnet", effort: "medium", mode: "편집 수락",
      name: "결제 실패 안내 문구", status: "idle", branch: "copy/pay-failed",
      last: "문구 세 가지를 화면에 넣어 뒀어요. 골라 주세요.", time: "2시간", ctx: 21, changes: 2,
    },
  ];

  // The conversation of the session the demo opens most: enough of every
  // kind of block to show how a long agent turn reads on a phone.
  const chats = {
    s1: [
      { t: "user", text: "모바일 채팅 화면에서 승인 카드가 화면 맨 위에 떠서 한 손으로 누르기 힘들어. 컴포저 바로 위로 옮기고, 스와이프로 허용/거부할 수 있게 해줘.", time: "오후 9:12" },
      { t: "ai", md: "먼저 승인 UI가 어디서 그려지는지 확인할게요. `SessionScreen`의 헤더 스트립과 `ApprovalViews`를 같이 봐야 할 것 같아요." },
      {
        t: "tools", items: [
          { tool: "Read", arg: "ui/SessionScreen.kt", meta: "1,578줄" },
          { tool: "Read", arg: "ui/ApprovalViews.kt", meta: "531줄" },
          { tool: "Grep", arg: "ApprovalStrip", meta: "7곳" },
          { tool: "Read", arg: "ui/Composer.kt", meta: "649줄" },
        ],
      },
      { t: "ai", md: "원인을 찾았어요.\n\n- 승인은 헤더의 **스트립 스택** 8개 중 하나로 그려져요 (`SessionScreen.kt:843`).\n- 상세 텍스트에 높이 제한이 없어서, 긴 명령이면 **허용/거부 버튼이 화면 밖으로** 밀려날 수 있어요.\n\n컴포저 위에 `ApprovalDock`을 새로 두고, 헤더 스트립은 한 줄 요약만 남기겠습니다." },
      { t: "subagents", items: "s1" },
      {
        t: "edit", file: "ui/ApprovalDock.kt", add: 84, del: 0, isNew: true,
        diff: [
          { k: "add", n: 1, s: "@Composable" },
          { k: "add", n: 2, s: "fun ApprovalDock(request: Approval, onAnswer: (Answer) -> Unit) {" },
          { k: "add", n: 3, s: "    val offset = remember { Animatable(0f) }" },
          { k: "add", n: 4, s: "    SwipeToAnswer(offset, onAllow = { onAnswer(Allow) }," },
          { k: "add", n: 5, s: "        onDeny = { onAnswer(Deny) }) {" },
          { k: "add", n: 6, s: "        ApprovalCard(request, maxDetailLines = 6)" },
          { k: "add", n: 7, s: "    }" },
          { k: "add", n: 8, s: "}" },
        ],
      },
      {
        t: "edit", file: "ui/SessionScreen.kt", add: 12, del: 31,
        diff: [
          { k: "ctx", n: 841, s: "    // header strips" },
          { k: "del", n: 842, s: "    pendingApproval?.let { approval ->" },
          { k: "del", n: 843, s: "        ApprovalStrip(approval, expanded = true)" },
          { k: "del", n: 844, s: "    }" },
          { k: "add", n: 842, s: "    pendingApproval?.let { ApprovalSummaryChip(it) }" },
          { k: "ctx", n: 843, s: "    GoalStrip(goal)" },
        ],
      },
      { t: "ai", md: "독을 붙였어요. 이제 스와이프 임계값과 햅틱을 맞추는 중입니다.\n\n```kotlin\nval threshold = 96.dp          // 넘기면 확정\nval spring = spring<Float>(\n    dampingRatio = 0.8f, stiffness = 400f)\n```\n\n| 제스처 | 동작 |\n|---|---|\n| 오른쪽 스와이프 | 허용 |\n| 왼쪽 스와이프 | 거부 |\n| 길게 누르기 | 항상 허용… |" },
    ],
    s2: [
      { t: "user", text: "tsnet 연결이 실패하면 IVNP 오버레이로 넘어가는 순서를 설정에서 바꿀 수 있게 해줘.", time: "오후 8:47" },
      { t: "ai", md: "`internal/mesh/dial.go`의 다이얼 순서가 하드코딩되어 있네요. `DialOrder` 설정을 추가하고 폴백 체인을 그 순서대로 만들겠습니다." },
      { t: "tools", items: [{ tool: "Read", arg: "internal/mesh/dial.go", meta: "412줄" }, { tool: "Edit", arg: "internal/mesh/dial.go", meta: "+48 −19" }, { tool: "Edit", arg: "internal/mesh/config.go", meta: "+22" }, { tool: "Write", arg: "internal/mesh/dial_order_test.go", meta: "+96" }] },
      { t: "ai", md: "구현을 마쳤어요. 폴백이 동시에 두 경로를 열 수 있어서, **경합 조건 테스트**를 돌려 확인하려고 합니다." },
    ],
    s5: [
      { t: "user", text: "결제 웹훅이 실패하면 지금은 한 번만 재시도하는데, 제대로 된 재시도 큐를 만들어줘.", time: "오후 8:30" },
      { t: "ai", md: "현재 구조를 살펴봤어요. `webhook/dispatcher.ts`가 실패 시 즉시 한 번 재전송하고 끝나네요. 큐 테이블과 워커를 추가하는 방향으로 계획을 세웠는데, **정책 하나**는 정해 주셔야 해요." },
    ],
    generic: [
      { t: "user", text: "이어서 진행해줘.", time: "오후 7:02" },
      { t: "ai", md: "네, 남은 작업을 이어서 할게요." },
      { t: "tools", items: [{ tool: "Read", arg: "README.md", meta: "68줄" }, { tool: "Bash", arg: "git status --short", meta: "변경 3" }] },
      { t: "ai", md: "작업을 마쳤어요. 변경 사항은 **변경** 탭에서 확인할 수 있습니다." },
    ],
  };

  // what is not committed yet, by folder: each is a repository of its own
  const changes = {
    mako: [
      { file: "app/android/…/ui/ApprovalDock.kt", status: "A", add: 84, del: 0 },
      { file: "app/android/…/ui/SessionScreen.kt", status: "M", add: 12, del: 31 },
      { file: "app/android/…/ui/ApprovalViews.kt", status: "M", add: 26, del: 8 },
      { file: "app/android/…/ui/Motion.kt", status: "M", add: 9, del: 2 },
      { file: "app/android/…/ui/SwipeToAnswer.kt", status: "A", add: 61, del: 0 },
      { file: "app/android/…/res/values/strings.xml", status: "M", add: 4, del: 1 },
      { file: "app/android/…/ui/ApprovalStrip.kt", status: "D", add: 0, del: 118 },
    ],
    ggui: [{ file: "layout/cache.go", status: "A", add: 132, del: 0 }, { file: "layout/measure.go", status: "M", add: 18, del: 44 }],
    "homun-api": [
      { file: "webhook/signature.ts", status: "A", add: 73, del: 0 }, { file: "webhook/dispatcher.ts", status: "M", add: 21, del: 6 },
      { file: "webhook/retry.ts", status: "A", add: 58, del: 0 }, { file: "webhook/dispatcher.test.ts", status: "M", add: 96, del: 12 }, { file: "config/webhook.yaml", status: "M", add: 5, del: 1 },
    ],
    "homun-web": [{ file: "app/pay/failed.tsx", status: "M", add: 34, del: 9 }, { file: "messages/ko.json", status: "M", add: 6, del: 2 }],
    blog: [{ file: "posts/mesh.md", status: "A", add: 88, del: 0 }],
    atlas: [
      { file: "migrations/0042_split_orders.sql", status: "A", add: 64, del: 0 }, { file: "schema/orders.sql", status: "M", add: 22, del: 17 }, { file: "openapi/orders.yaml", status: "M", add: 140, del: 38 },
      { file: "openapi/refunds.yaml", status: "M", add: 52, del: 11 }, { file: "internal/orders/store.go", status: "M", add: 31, del: 26 },
    ],
  };

  const dir = (name, children) => ({ name, dir: true, children }), doc = (name, size) => ({ name, size });
  const files = {
    mako: [dir("app", 3), dir("cmd", 4), dir("docs", 12), dir("internal", 9), dir("pkg", 3), dir("proto", 1), doc("AGENTS.md", "1.1 KB"), doc("CHANGELOG.md", "212 KB"), doc("DEVELOP.md", "38 KB"), doc("Makefile", "9.4 KB"), doc("README.md", "5.2 KB"), doc("go.mod", "4.8 KB")],
    ggui: [dir("cmd", 2), dir("layout", 14), dir("text", 11), dir("widget", 26), doc("README.md", "7.9 KB"), doc("go.mod", "1.2 KB")],
    other: [dir("docs", 3), dir("src", 8), dir("test", 5), doc("LICENSE", "1.0 KB"), doc("README.md", "2.6 KB")],
  };

  const terminal = [
    ["dim", "╭────────────────────────────────────────────╮"],
    ["dim", "│ ✻ Claude Code   ~/src/mako (mobile-v2)     │"],
    ["dim", "╰────────────────────────────────────────────╯"],
    ["", ""],
    ["mint", "● Edit(ui/ApprovalDock.kt)"],
    ["dim", "  ⎿ 84줄 추가"],
    ["mint", "● Edit(ui/SessionScreen.kt)"],
    ["dim", "  ⎿ 12줄 추가, 31줄 삭제"],
    ["", ""],
    ["mint", "● Bash(./gradlew :app:testDebugUnitTest)"],
    ["dim", "  ⎿ > Task :app:compileDebugKotlin"],
    ["dim", "    > Task :app:testDebugUnitTest"],
    ["", "    ApprovalDockTest > swipeRightAllows PASSED"],
    ["", "    ApprovalDockTest > swipeLeftDenies PASSED"],
    ["", "    ApprovalDockTest > longDetailKeepsButtons PASSED"],
    ["mint", "    BUILD SUCCESSFUL in 41s"],
    ["", ""],
    ["violet", "✻ 스와이프 임계값 맞추는 중… (2m 14s · esc로 중단)"],
  ];

  const usage = [
    { agent: "claude", plan: "Max 20x", node: "Ultra", limits: [{ label: "5시간", pct: 62, reset: "1시간 48분 뒤" }, { label: "주간", pct: 38, reset: "목요일 오전 9시" }] },
    { agent: "codex", plan: "Pro", node: "forge", limits: [{ label: "5시간", pct: 91, reset: "37분 뒤", warn: true }, { label: "주간", pct: 54, reset: "일요일 자정" }] },
  ];

  const routines = [
    { id: "r1", name: "CI 실패 자동 수정", trigger: "CI 실패 시", node: "forge", on: true, last: "12분 전 실행 · 진행 중" },
    { id: "r2", name: "아침 PR 리뷰", trigger: "평일 08:30", node: "ultra", on: true, last: "오늘 08:30 · PR 3건 리뷰" },
    { id: "r3", name: "의존성 업데이트", trigger: "매주 월 06:00", node: "forge", on: false, last: "지난주 월요일" },
  ];

  const panels = [
    { id: "kanban", name: "칸반", origin: "kanban 플러그인", icon: "kanban", summary: "진행 4 · 검토 2 · 완료 11" },
    { id: "ci", name: "CI 상태", origin: "ci-status 플러그인", icon: "bolt", summary: "main ✓ · mobile-v2 실행 중" },
    { id: "bench", name: "벤치마크 결과", origin: "claude가 표시", icon: "usage", summary: "레이아웃 재배치 −38%" },
  ];

  // what is never asked again, and what was answered where
  const rules = [
    { id: "k1", text: "git status, git diff", scope: "모든 프로젝트", used: 212 },
    { id: "k2", text: "./gradlew test", scope: "mako", used: 38 },
  ];
  const answers = [
    { text: "pnpm install", session: "결제 웹훅 재시도", by: "이 휴대폰", verdict: "allow", time: "32분 전" },
    { text: "git push origin fix/412-wrap", session: "텍스트 줄바꿈 버그 #412", by: "Ultra", verdict: "allow", time: "41분 전" },
    { text: "docker system prune -a", session: "CI 실패 자동 수정", by: "이 휴대폰", verdict: "deny", time: "1시간 전" },
    { text: "./gradlew test", session: "모바일 v2 프로토타입", by: "규칙", verdict: "allow", time: "1시간 전" },
    { text: "git push origin mobile-v2", session: "모바일 v2 프로토타입", by: "MacBook Pro", verdict: "allow", time: "어제" },
  ];
  // what a new session is likely for, read from the projects
  const ideas = [
    { icon: "bolt", text: "mobile-v2의 실패한 CI 고치기" },
    { icon: "question", text: "이슈 #421 재현하고 원인 찾기" },
    { icon: "merge", text: "PR #415 리뷰 의견 반영하기" },
  ];

  const slashCommands = [
    { cmd: "/compact", desc: "컨텍스트를 요약해 비우기" }, { cmd: "/review", desc: "변경 사항 코드 리뷰" },
    { cmd: "/btw", desc: "기록에 남지 않는 곁질문" }, { cmd: "/model", desc: "모델과 추론 강도 바꾸기" },
    { cmd: "//ship", desc: "메타 프롬프트 · 커밋하고 PR 열기" }, { cmd: "//triage", desc: "메타 프롬프트 · 이슈 분류" },
  ];

  window.DB = { nodes, spaces, projects, sessions, chats, changes, files, terminal, usage, routines, panels, rules, answers, ideas, slashCommands };
})();

# 모바일 v2 레퍼런스

코딩 에이전트를 휴대폰에서 다루는 제품들과, 거기서 빌려 올 UI/UX 패턴을 모은 자료입니다.
2026-12-30 기준으로 공식 문서·체인지로그·저장소·앱 스토어 정보를 확인해 정리했습니다.

- [`research-full.md`](research-full.md) — 제품별 상세 조사 원문(영문). 출처 링크와 스크린샷 원본 URL 포함.
- [`trends-2026.md`](trends-2026.md) — 2026 디자인·UX 조사와, 그 근거로 v2에서 바꾼 것.
- [`shots/`](shots) — 앱 스토어 스크린샷 50장(폭 400px). 각 회사의 마케팅 이미지이므로 **참고용으로만** 두고 저장소에 커밋하거나 재배포하지 마세요.

스크린샷은 실제 사용이 아니라 마케팅 렌더를 본 것이고, 일부 불만 사례는 경쟁사가 쓴 비교 글에서 나왔습니다. 원문에 표시해 두었습니다.

## 1. 비슷한 제품 (모바일 지원)

| 제품 | 플랫폼 | 공개 여부 | 연결 방식 | 눈여겨볼 점 | 스크린샷 |
|---|---|---|---|---|---|
| [Claude 앱 · Remote Control](https://code.claude.com/docs/en/remote-control) | iOS, Android, 웹 | 비공개 | Anthropic 서버 경유(아웃바운드 HTTPS) | 권한 모드 4종, 막혔을 때·끝났을 때만 푸시, 책상 앞에 있으면 알림 생략 | — |
| [Codex (ChatGPT 모바일)](https://openai.com/index/work-with-codex-from-anywhere/) | iOS, Android | 비공개 | 릴레이, QR 페어링 | 호스트 전환, 실행 중 끼어들기(steer), diff·테스트 결과 스트리밍 | — |
| [Grok Build (구 Cursor)](https://docs.grok.com/build/agents-window/cloud-agent/mobile.md) | iOS, Android | 비공개 | 클라우드 에이전트·내 컴퓨터 | 목록 위에 붙은 컴포저, 에이전트 8개까지 Live Activity | `grok1`–`grok6` |
| [GitHub Mobile · Copilot](https://docs.github.com/en/copilot/how-tos/use-copilot-agents/cloud-agent/use-cloud-agent-on-mobile) | iOS, Android | 비공개 | 클라우드, `/remote on` | Android 16 Live Updates 지원, 작은 화면용 diff(파일 접기·본 파일 체크) | `gh_inbox`, `gh_files` |
| [Google Antigravity 모바일](https://antigravity.google/blog/antigravity-mobile/) | Android, iOS | 비공개 | 원격 에이전트, QR 페어링 | **컴포저 위에 붙은 승인 카드**(명령·작업 폴더·거부/허용), 기기 전환기, 폴더블 2단 | `agy1`–`agy4` |
| [Devin](https://apps.apple.com/us/app/devin/id6803634474) | iOS | 비공개 | 클라우드 | "Needs you" 카드 스택, "Worked for 31s ›" 접기, 구획별 리뷰 | `devin1`–`devin4` |
| [Happy](https://github.com/slopus/happy) | iOS, Android, 웹 | MIT | E2EE 릴레이 | 모델 고르는 자리에서 사용량·리셋 시각 표시, 기기 간 초안 동기화 | `happy1`–`happy4` |
| [Paseo](https://github.com/getpaseo/paseo) | iOS, Android, 웹 | 공개 | 호스트 데몬(SSH·Tailscale) 또는 E2EE 릴레이 | **상태별로 묶은 홈**(입력 필요 → 검토 → 작업 중 → 완료), 2줄 터미널 키 격자 | `paseo1`–`paseo5` |
| [T3 Code](https://github.com/pingdotgg/t3code) | iOS, Android, 웹 | MIT | LAN·Tailscale QR, 릴레이 | "보내지 못함 — 다시 연결되면 전송" 큐, 스누즈, **잠금 화면 집계**("3개 실행 · 2개 확인 필요") | `t3_1`–`t3_6` |
| [Sozoro (구 CC Pocket)](https://github.com/K9i-0/ccpocket) | iOS, Android | 공개 | 같은 Wi-Fi·Tailscale 직접 | **목록에서 바로 승인**(거부 / 이 세션만 / 허용), 서브에이전트 칩, 5시간 사용량 띠 | `soz1`–`soz4` |
| [OpenCode 모바일](https://opencode.ai/mobile) | iOS, Android | 미확인 | 일회용 QR, 터널·LAN | "Catch Up" 한 줄 큐, "Used 7 tools" 한 줄 접기 | `oc1`–`oc4` |
| [Moshi](https://apps.apple.com/us/app/moshi-herdr-tmux-on-ssh-mosh/id6757859949) | iOS, watchOS | 비공개 | Mosh·SSH 직접 | **앱을 열지 않고 승인**(Live Activity의 거부/허용), 사용량 위젯 | `moshi1`–`moshi6` |
| [Nimbalyst (구 Crystal)](https://nimbalyst.com/mobile-agent-management/) | iOS | MIT | E2EE 동기화 서버 | 오프라인에서도 읽히는 기록, 컨텍스트 % 색 변화 | `nim_*` |
| [Bionic (LM Studio)](https://lmstudio.ai/blog/bionic-ios) | iOS | 비공개 | Tailscale 기반 E2EE | 기기 목록과 기기 통합 "최근", 받아쓰기는 초안까지만(자동 전송 없음) | — |
| [Tactic Remote](https://apps.apple.com/us/app/tactic-remote-ai-coding/id6758008464) | iOS | 비공개 | LAN | 키 줄 + 슬래시 명령 칩 두 줄 | `tactic*` |
| [Linear Mobile](https://linear.app/changelog/2026-07-30-coding-sessions-on-mobile) | iOS, Android | 비공개 | 클라우드 | diff 줄을 눌러 지시에 첨부, 부분 스와이프 액션 | `lin_inbox`, `lin_agent` |

짧게 확인한 것(HAPI, Amp, Replit, Paradev, Conductor, Omnara)과 제외한 것(Warp, Jules, Vibe Kanban 등)은 원문 1.15절에 있습니다.

터미널 앱에서 빌릴 것: Termius(스페이스를 길게 눌러 끌면 방향키), Prompt 3(사용자 정의 키 줄·스니펫), Termux(설정 파일로 정의하는 키 줄), La Terminal(원격 프로그램 상태 표시).

## 2. 가장 강한 패턴 → v2 반영

| # | 패턴 | 대표 제품 | v2 프로토타입에서 |
|---|---|---|---|
| 1 | 홈을 "무엇이 나를 기다리나" 순으로 묶기 | Paseo, Moshi, Antigravity | **지금** 탭: 확인 필요 → 작업 중 → 완료 → 쉬는 중 |
| 2 | 세션을 열지 않고 목록에서 승인 | Sozoro | 승인 카드에 명령 전문·작업 폴더·이유, 스와이프로 허용/거부 |
| 3 | 승인 카드를 컴포저 위에 붙이기 | Antigravity | 세션 화면의 **독**(dock). v1은 화면 맨 위였음 |
| 4 | 잠금 화면 집계 한 장 | T3 Code, GitHub, Moshi | 잠금 화면 데모: 진행 중 요약 + 알림에서 허용/거부/답장 |
| 5 | 막혔을 때·끝났을 때만 알림 | Antigravity, Claude | 알림 설정을 종류별로, 앱이 열려 있을 때 따로 |
| 6 | 도구 호출을 한 줄로 접기 | OpenCode, Devin, Paseo | "도구 4개 · Read · Grep" 한 줄, 마지막 묶음만 펼침 |
| 7 | 컴퓨터를 1급 차원으로 | Antigravity, T3 Code, Bionic | **컴퓨터** 탭: 메시 지도, 경로(직접·오버레이·I2P), 부하 |
| 8 | 컴포저 파워 줄(`/`, `@`, 이미지, 음성) | Sozoro, Paseo | `+` 시트, `/` 입력 시 명령 팝업, 음성 입력 |
| 9 | 받아쓰기는 초안까지 | Bionic | 음성 입력이 입력창에만 채움 |
| 10 | 휴대폰 크기 diff 리뷰 | GitHub, Paseo, Linear | **변경** 뷰: 파일별 접기, 줄 눌러 코멘트, 모아서 리뷰 전송 |
| 11 | 오프라인을 정직하게 | T3 Code, Nimbalyst | 오프라인 상태 문구, "다음 턴에 전송" 큐 |
| 12 | 사용량을 결정하는 자리에 | Happy, Moshi | **나** 탭 사용량 게이지, 세션의 컨텍스트 링 |
| 13 | 터미널을 채팅과 동등하게 | T3 Code, Paseo, Termius | 2줄 키 바, 고정 수식 키, 방향키 묶음 |
| 14 | 정리 동사(고정·스누즈·정리) | T3 Code, Linear | 병합된 세션의 "정리", 고정, 잠재우기 |

## 3. 피해야 할 실패

- **승인이 전달되지 않아 세션이 멈춤.** 승인에는 수신 확인·타임아웃·멱등성·"먼저 답한 쪽이 이김"이 필요합니다.
- **승인하려면 세션을 열어야 함.** 병렬 작업이 직렬이 됩니다. Claude 앱이 목록 승인을 잠시 없앴다가 며칠 만에 되돌렸습니다.
- **대충 보고 승인.** 작은 화면에서 생기기 쉽습니다. v2는 카드에 명령 전문을 보이고, 답을 몇 초간 되돌릴 수 있게 합니다.
- **호스트 상태가 모호함.** "연결 안 됨"이 에이전트가 멈췄다는 뜻인지 알 수 없으면 안 됩니다. 컴퓨터 상태와 세션 상태를 따로 보여야 합니다.
- **스크롤·내비게이션 회귀.** 기록이 튀거나, 탭이 목록 대신 마지막 채팅을 다시 여는 문제가 여러 앱에서 반복됐습니다.
- **버전 불일치.** 앱과 서버 버전이 어긋나 "지원하지 않는 클라이언트"가 뜨는 경우.

## 4. 아무도 잘 못 채운 자리 (mako가 가질 수 있는 것)

1. **진짜 함대(fleet) 뷰.** 대부분 휴대폰을 호스트 하나씩에 짝짓습니다. 여러 컴퓨터의 토폴로지를 보여 주거나, 깨어 있는 동료를 거쳐 다른 호스트에 닿는 제품이 없습니다.
2. **구조적으로 비공개.** 1차 제품들은 벤더 클라우드를 거치고 기록을 거기 둡니다. 메시 직접 연결은 mako의 기본값입니다.
3. **서브에이전트·팀 감독.** 목록이 평평합니다. 노드별 중지·승인·사용량이 있는 에이전트 트리는 휴대폰에 없습니다.
4. **승인 정책과 기록.** 비슷한 요청 일괄 승인, 위험 등급, 컴퓨터별 규칙, 어느 기기에서 무엇을 승인했는지의 기록.
5. **Android 동등성.** Android Live Updates를 확인한 곳은 GitHub뿐이고, Moshi·Nimbalyst·Bionic은 iOS 전용입니다.
6. **채팅과 터미널을 동등하게.** Paseo와 T3 Code만 시도합니다.
7. **여러 클라이언트의 의미.** 휴대폰·데스크톱·터미널이 한 세션을 함께 몰 때 무슨 일이 일어나는지 설명하는 제품이 없습니다. mako는 "먼저 답한 쪽이 이김"과 공유되는 읽음 상태를 이미 갖고 있습니다.

## 5. 시각·모션 경향

- 거의 검은 바탕 + 강조색 하나, 머리카락 굵기 경계선. 색은 상태에만 씁니다.
- 고정폭 글꼴은 코드·경로·브랜치·명령에만.
- 떠 있는 유리 크롬(둥근 뒤로 버튼, 가운데 제목 알약, 떠 있는 하단 바). 밀도 높은 도구에서는 굴절 없이 반투명 + 하이라이트만, 대비 강화 설정에서는 불투명 대체.
- 행동은 모두 아래쪽에: 컴포저, 승인 카드, 병합 바.
- Android는 고정 시간보다 스프링(Material 3 Expressive), 진행 구간이 있는 Live Update 칩.

디자인 글: [UX for Agents: Ambient](https://www.langchain.com/blog/ux-for-agents-part-2-ambient) ·
[Linear의 Liquid Glass 해석](https://linear.app/now/linear-liquid-glass) ·
[Linear Mobile Diffs](https://linear.app/now/mobile-diffs) ·
[Android 16 진행 중심 알림](https://developer.android.com/about/versions/16/features/progress-centric-notifications) ·
[Termius 터치 터미널](https://termius.com/blog/new-touch-terminal-on-ios) ·
[Tailscale iOS 재설계](https://tailscale.com/blog/reimagining-tailscale-for-ios)

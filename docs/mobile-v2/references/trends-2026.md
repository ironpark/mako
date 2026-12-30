# 2026 디자인·UX 조사와 v2 반영

2026-12-30 조사. **원문 확인**은 해당 페이지를 직접 읽은 것이고, 나머지는 검색 요약으로만 본 것입니다.

## 근거와 반영

| 알게 된 것 | 출처 | v2에서 바꾼 것 |
|---|---|---|
| 버튼의 크기와 위치가 바뀌면 익히기 어렵고 예측하기 힘들다. 누르는 영역은 1cm × 1cm, 간격은 0.4cm | [NN/g, Liquid Glass](https://www.nngroup.com/articles/liquid-glass) (원문 확인) | 하단 바 네 자리를 고정하고 표시만 움직임. 전에는 현재 탭이 넓어지며 나머지가 밀렸음 |
| 이메일 동작에서 글자 이름표를 없애자 사용성이 떨어졌다 | [Google Design, 표현적 디자인 연구](https://design.google/library/expressive-material-design-google-research) (원문 확인) | 하단 바 이름표를 항상 표시 |
| 중요한 버튼을 키우고 손 가까이 두면 더 빨리 찾는다. "최대 4배"는 이메일 보내기 버튼 한 과제의 시선 추적 결과이고, Google 자체 연구다 | 위와 같음 (원문 확인) | 주 동작 하나만 크게 유지. 누르면 모양이 바뀌고 옆 버튼이 비켜 줌 |
| 글자 위에 글자, 콘텐츠 위의 반투명은 읽기 어렵다 | NN/g (원문 확인) | 유리 효과를 쓰지 않음. 떠 있는 것은 불투명. 대비 높이기 설정 지원 |
| 사용자는 권한 요청의 93%를 그대로 허용하고, 갈수록 덜 살펴본다 | [Anthropic, auto mode](https://www.anthropic.com/engineering/claude-code-auto-mode) (원문 확인) | 승인을 두 단계로 나눔. 되돌릴 수 없는 것은 길게 눌러야 하고 일괄·스와이프·알림에서 허용 불가. 반복되는 가벼운 것은 규칙으로 제안 |
| 위험도별 구분, 가벼운 것만 일괄 처리, 감사 기록이 권장된다 | [human-in-the-loop 설계 글](https://vdf.ai/blog/human-in-the-loop-ai-agents/) 등 (검색 요약, 업체 블로그) | 요청마다 무엇을 건드리는지 표시, 승인 기록 화면 |
| 에이전트의 긴 작업은 믿거나 검사해야 하는데 지금 화면은 둘 다 돕지 못한다 | [UX Tigers](https://www.uxtigers.com/post/2026-predictions-halfway) (검색 요약) | 끝난 일을 결과 한 문장 + 근거 + **확인하지 못한 것**으로 표시 |
| 자리를 비운 사이의 일을 모아 주는 화면이 메일 앱 등에서 늘고 있다 | [Gmail AI Inbox](https://workspaceupdates.googleblog.com/2026/10/gmails-ai-inbox-is-rolling-out-to-paid-Workspace-users.html), [Replit](https://docs.replit.com/use-cases/catch-up-while-away) (검색 요약) | "하나씩 따라잡기" |
| 뒤로 가기 미리보기: 90%까지 축소, 가장자리에서 8dp | [Android predictive back](https://developer.android.com/design/ui/mobile/guides/patterns/predictive-back) (원문 확인) | 뒤로 가기 제스처를 같은 규격으로 교체 |
| 목록에서 상세로 갈 때 컨테이너 변환은 `sharedBounds()` | [Compose shared elements](https://developer.android.com/develop/ui/compose/animation/shared-elements) (검색 요약) | 누른 줄이 화면으로 펼쳐지고 다시 그 줄로 접힘 |
| Live Update는 진행 중이고, 사용자가 시작했고, 시간이 중요한 일에만. 알림성 내용은 안 됨 | [Android Live Updates](https://developer.android.com/develop/ui/views/notifications/live-update) (원문 확인) | 잠금 화면의 진행 카드에서 승인 대기 줄을 뺌. 승인은 일반 알림으로 |
| 길게 누르기와 밀기는 눈에 보이는 단서가 없어 찾기 어렵다 | [GhostUI](https://arxiv.org/abs/2601.19258) (검색 요약) | 처음 세 번은 카드가 스스로 살짝 밀려 보임. 같은 동작의 버튼은 항상 있음 |

## 따르지 않은 것

- **Liquid Glass 재질**: 긴 글과 코드가 화면의 대부분이라 읽기를 해칩니다.
- **강한 색과 큰 모양을 곳곳에**: 이 앱에서 색은 상태를 뜻합니다. Google 연구에서도 현대적으로 보이지만 사용성이 떨어진 사례가 있었습니다.

## 아직 모르는 것

- 무거운 승인 700ms가 적당한지는 실제 사용자로 확인해야 합니다.
- 위험 등급을 누가 어떻게 매길지는 mako 서버 쪽 설계가 필요합니다. 프로토타입에서는 데이터에 적혀 있습니다.

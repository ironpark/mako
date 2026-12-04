use alloc::{format, string::ToString, vec, vec::Vec};
use serde_json::{Value, json};

use crate::{
    ScopeContext,
    benchmark::{MAX_LIMIT, MIN_LIMIT, State},
};

pub fn tr<'a>(ctx: &ScopeContext, en: &'a str, ko: &'a str) -> &'a str {
    if ctx
        .locale
        .split('-')
        .next()
        .is_some_and(|tag| tag.eq_ignore_ascii_case("ko"))
    {
        ko
    } else {
        en
    }
}

fn history(ctx: &ScopeContext, state: &State, detail: bool) -> Value {
    let t = |en, ko| tr(ctx, en, ko);
    if state.runs.is_empty() {
        let mut empty = json!({"kind":"empty","key":"wasm-empty","icon":"radar",
            "text":t("No Wasm runs yet", "아직 실행 기록 없음")});
        if detail {
            empty["children"] = json!([{"kind":"button","key":"det-run-empty","text":t("Run now","지금 실행"),
                "variant":"primary","onTap":["runCompute"]}]);
        }
        return empty;
    }
    let mut labels = vec![t("Run", "실행"), t("Limit", "상한"), t("Primes", "소수")];
    if detail {
        labels.push(t("Largest", "최대 소수"));
    }
    labels.push("SHA-256");

    let rows: Vec<_> = state
        .runs
        .iter()
        .rev()
        .map(|r| {
            let mut cells = vec![
                format!("#{}", r.run),
                r.limit.to_string(),
                r.prime_count.to_string(),
            ];
            if detail {
                cells.push(r.largest_prime.to_string());
            }
            cells.push(format!("{}…", r.digest.get(..14).unwrap_or(&r.digest)));
            let children: Vec<_> = cells
                .into_iter()
                .map(|cell| json!({"kind":"text","text":cell,"variant":"mono","size":"small"}))
                .collect();
            json!({"kind":"row","key":format!("r-{}", r.run),"children":children})
        })
        .collect();
    json!({"kind":"card","text":t("Run History","실행 기록"),"icon":"radar","children":[
        {"kind":"table","key":if detail {"det-table"} else {"panel-hist-table"},"variant":"striped","labels":labels,"children":rows}
    ]})
}

pub fn panel(ctx: &ScopeContext, state: &State) -> Value {
    let t = |en, ko| tr(ctx, en, ko);
    let latest = state.runs.last();
    let mut reports = Vec::new();
    if let Some(r) = latest {
        let summary = json!({"run":r.run,"limit":r.limit,"primes":r.prime_count,"largest":r.largest_prime,"sha256":r.digest});
        reports.push(json!({"kind":"card","text":t("Latest SHA-256","최근 SHA-256"),"icon":"file-code","children":[
            {"kind":"code","key":"digest-code","language":"json","text":format!("{summary:#}")}
        ]}));
    }
    reports.push(history(ctx, state, false));
    let toolbar = json!({"kind":"row","key":"tb","variant":"toolbar","children":[
        {"kind":"text","text":t("Wasm Lab","Wasm 랩"),"weight":"semibold","grow":1},
        {"kind":"button","key":"tb-run","icon":"rocket","variant":"ghost","onTap":["runCompute"]},
        {"kind":"button","key":"tb-tab","icon":"radar","variant":"ghost","onTap":["openDetail"]},
        {"kind":"button","key":"tb-clear","icon":"trash-2","variant":"ghost","onTap":["clearHistory"]}
    ]});
    let stats = json!({"kind":"grid","columns":2,"gap":8,"children":[
        {"kind":"stat","key":"st-primes","text":t("Primes","소수 개수"),"value":latest.map_or_else(|| "—".into(), |r| r.prime_count.to_string()),
         "placeholder":latest.map_or_else(|| t("Not run yet","아직 실행 안 됨").into(), |r| format!("max {}", r.largest_prime)),
         "tone":"success","icon":"sparkles","onTap":["runCompute"]},
        {"kind":"stat","key":"st-runs","text":t("Runs","실행 횟수"),"value":latest.map_or(0, |r| r.run).to_string(),
         "placeholder":latest.and_then(|r| r.digest.get(..12)).unwrap_or("—"),
         "tone":"accent","icon":"radar","onTap":["openDetail"]}
    ]});
    let controls = json!({"kind":"card","key":"wasm-controls","text":t("Sieve + SHA-256 Workload","소수 체 + SHA-256 연산"),
    "children":[{"kind":"column","gap":8,"children":[
        {"kind":"slider","key":"limit-slider","value":state.limit.to_string(),"min":MIN_LIMIT,"max":MAX_LIMIT,"step":1000,
         "text":format!("{}: {}", t("Upper bound","상한값"), state.limit),"onChange":["setLimit"]},
        {"kind":"row","gap":8,"children":[
            {"kind":"progress","variant":"ring","progress":f64::from(state.limit)/f64::from(MAX_LIMIT),"tone":"accent"},
            {"kind":"button","key":"btn-run","text":t("Run in Wasm","Wasm에서 실행"),"icon":"rocket","variant":"primary","grow":1,"onTap":["runCompute"]}
        ]},
        {"kind":"button","key":"btn-open-tab","text":t("Open Report Tab","리포트 탭 열기"),"icon":"radar","variant":"outline","onTap":["openDetail"]}
    ]}]});
    json!({"kind":"column","fill":true,"gap":8,"children":[toolbar,
        {"kind":"split","key":"panel-split","direction":"auto","ratio":0.44,"grow":1,"children":[
            {"kind":"scroll","children":[{"kind":"column","gap":10,"children":[
                {"kind":"alert","variant":"soft","tone":"accent","icon":"code-xml","text":t("Rust WebAssembly Component","Rust WebAssembly 컴포넌트"),
                 "placeholder":"wasm32-wasip2 · mako:plugin@2.0.0"},stats,controls
            ]}]},
            {"kind":"scroll","children":[{"kind":"column","gap":10,"children":reports}]}
        ]}
    ]})
}

pub fn detail(ctx: &ScopeContext, state: &State) -> Value {
    let t = |en, ko| tr(ctx, en, ko);
    let key = ctx.tab_instance.as_deref().unwrap_or("overview");
    let params = ctx
        .tab_params_json
        .as_deref()
        .and_then(|s| serde_json::from_str::<Value>(s).ok());
    let meta = json!({"runtime":"Rust wasm32-wasip2","world":"mako:plugin@2.0.0","tabKey":key,
        "params":params,"scope":ctx.scope,"standalone":ctx.standalone,"runs":state.runs.len()});
    json!({"kind":"column","fill":true,"gap":10,"children":[
        {"kind":"row","key":"det-tb","variant":"toolbar","children":[
            {"kind":"chip","text":format!("wasm:{key}"),"icon":"code-xml","tone":"accent","variant":"soft"},
            {"kind":"spacer"},
            {"kind":"button","key":"det-run","text":t("Run Again","다시 실행"),"icon":"rocket","variant":"primary","onTap":["runCompute"]},
            {"kind":"button","key":"det-close","text":t("Close","닫기"),"icon":"x","variant":"ghost","onTap":["closeDetail"]}
        ]},
        {"kind":"scroll","grow":1,"children":[{"kind":"column","gap":12,"children":[
            {"kind":"card","text":t("WebAssembly Instance Context","WebAssembly 인스턴스 컨텍스트"),"icon":"code-xml","children":[
                {"kind":"code","key":"det-meta","language":"json","text":format!("{meta:#}")}
            ]},history(ctx,state,true)
        ]}]}
    ]})
}

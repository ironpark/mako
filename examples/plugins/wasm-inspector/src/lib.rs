#![cfg_attr(target_family = "wasm", no_std)]

extern crate alloc;

#[cfg(target_family = "wasm")]
mod allocator;

wit_bindgen::generate!({
    path: "../../../internal/plugin/hostapiv2/mako.wit",
    world: "plugin",
});

mod benchmark;
mod ui;

use alloc::{
    format,
    string::{String, ToString},
    vec,
    vec::Vec,
};
use benchmark::{MAX_LIMIT, MIN_LIMIT, Run, State};
use exports::mako::plugin::guest::Guest;
use mako::plugin::{log, storage, types::*, window};
use spin::Mutex;

const STORAGE_KEY: &str = "wasm-inspector:state";

// Both manifest blocks and the command share the plugin's global storage.
static STATE: Mutex<Option<State>> = Mutex::new(None);
static VIEWS: Mutex<Vec<BlockInstance>> = Mutex::new(Vec::new());

struct Inspector;
type Reply = Result<EffectsEnvelope, String>;

fn effects() -> EffectsEnvelope {
    EffectsEnvelope {
        output: Vec::new(),
        refresh: None,
        reloads: Vec::new(),
        subscribes: Vec::new(),
        logs: Vec::new(),
    }
}

fn host_error(operation: &str, e: HostError) -> String {
    let mut message = format!("{operation} ({:?}, {}): {}", e.code, e.reason, e.message);
    if let Some(ms) = e.retry_after_ms {
        message.push_str(&format!(" (retry after {ms} ms)"));
    }
    message
}

impl EffectsEnvelope {
    fn warn_on_error(&mut self, operation: &str, result: Result<(), HostError>) {
        if let Err(error) = result {
            self.logs.push(WriteRequest {
                level: LogLevel::Warn,
                message: host_error(operation, error),
            });
        }
    }
}

fn state() -> Result<State, String> {
    let mut cache = STATE.lock();
    if let Some(state) = cache.as_ref() {
        return Ok(state.clone());
    }
    let stored = storage::get_item(&GetItemRequest {
        key: STORAGE_KEY.into(),
        scope: String::new(),
    })
    .map_err(|e| host_error("storage.get-item", e))?;
    let state = if stored.found {
        State::decode(stored.value.as_bytes())?
    } else {
        State::default()
    };
    *cache = Some(state.clone());
    Ok(state)
}

fn persist(state: State) -> Reply {
    let value = serde_json::to_string(&state).map_err(|e| e.to_string())?;
    storage::set_item(&SetItemRequest {
        key: STORAGE_KEY.into(),
        scope: String::new(),
        value,
    })
    .map_err(|e| host_error("storage.set-item", e))?;
    *STATE.lock() = Some(state);
    Ok(EffectsEnvelope {
        reloads: VIEWS.lock().clone(),
        ..effects()
    })
}

fn same_view(a: &BlockInstance, b: &BlockInstance) -> bool {
    a.block_id == b.block_id && a.scope == b.scope && a.instance_id == b.instance_id
}

fn open_report(ctx: &ScopeContext, limit: u32, run: Option<&Run>) -> Result<(), HostError> {
    let mut request = OpenTabRequest {
        block: "detail".into(),
        key: "overview".into(),
        icon: "radar".into(),
        title: ui::tr(ctx, "Wasm Report", "Wasm 리포트").into(),
        scope: String::new(),
        preview: false,
        params: vec![("limit".into(), limit.to_string())],
    };
    if let Some(r) = run {
        request.key = format!("run-{}", r.run);
        request.title = format!("Wasm #{} (≤{})", r.run, r.limit);
        request.params = vec![
            ("run".into(), r.run.to_string()),
            ("limit".into(), r.limit.to_string()),
            ("primeCount".into(), r.prime_count.to_string()),
            ("largestPrime".into(), r.largest_prime.to_string()),
            ("digest".into(), r.digest.clone()),
        ];
    }
    window::open_tab(&request)
}

fn run_bench(ctx: &ScopeContext, open: bool) -> Reply {
    let mut state = state()?;
    let run = state.compute()?;
    let mut reply = persist(state)?;
    // A failed window intent must still deliver the committed run's reloads.
    if open {
        reply.warn_on_error("window.open-tab", open_report(ctx, run.limit, Some(&run)));
    }
    let message = format!(
        "Wasm #{}: {} primes (≤{})",
        run.run, run.prime_count, run.limit
    );
    reply.warn_on_error("window.toast", window::toast(&ToastRequest { message }));
    Ok(reply)
}

impl Guest for Inspector {
    fn activate() -> Reply {
        let mut reply = effects();
        reply.warn_on_error(
            "log.write",
            log::write(&WriteRequest {
                level: LogLevel::Info,
                message: "Wasm Inspector activated".into(),
            }),
        );
        Ok(reply)
    }

    fn load(_: ScopeContext, block: BlockInstance) -> Reply {
        state()?;
        let mut views = VIEWS.lock();
        if !views.iter().any(|v| same_view(v, &block)) {
            views.push(block);
        }
        Ok(effects())
    }

    fn render(ctx: ScopeContext, block: BlockInstance) -> Reply {
        let state = state()?;
        let tree = match block.block_id.as_str() {
            "panel" => ui::panel(&ctx, &state),
            "detail" => ui::detail(&ctx, &state),
            id => return Err(format!("Unknown block {id}")),
        };
        Ok(EffectsEnvelope {
            output: serde_json::to_vec(&tree).map_err(|e| e.to_string())?,
            ..effects()
        })
    }

    fn event(
        ctx: ScopeContext,
        block: BlockInstance,
        name: String,
        args: Vec<String>,
        _: Vec<(String, String)>,
    ) -> Reply {
        match name.as_str() {
            "runCompute" => run_bench(&ctx, false),
            "setLimit" => {
                let value = args
                    .first()
                    .and_then(|s| s.parse::<f64>().ok())
                    .filter(|v| v.is_finite())
                    .ok_or("Expected a numeric sieve limit")?;
                let mut state = state()?;
                state.limit = (value as u32).clamp(MIN_LIMIT, MAX_LIMIT);
                persist(state)
            }
            "clearHistory" => {
                let mut state = state()?;
                state.runs.clear();
                persist(state)
            }
            "openDetail" => {
                let state = state()?;
                open_report(&ctx, state.limit, state.runs.last())
                    .map_err(|e| host_error("window.open-tab", e))?;
                Ok(effects())
            }
            "closeDetail" => {
                window::close_tab(&CloseTabRequest {
                    block: block.block_id,
                    key: ctx.tab_instance.unwrap_or(block.instance_id),
                })
                .map_err(|e| host_error("window.close-tab", e))?;
                Ok(effects())
            }
            _ => Err(format!("Unknown inspector event {name}")),
        }
    }

    fn plugin_events(_: ScopeContext, _: Vec<PluginEvent>) -> Reply {
        Ok(effects()) // No subscriptions.
    }

    fn command(ctx: ScopeContext, name: String, _: String) -> Reply {
        match name.as_str() {
            "run-bench" => run_bench(&ctx, true),
            _ => Err(format!("Unknown inspector command {name}")),
        }
    }

    fn call_tool(_: ScopeContext, name: String, _: Vec<u8>) -> Reply {
        Err(format!("Unknown inspector tool {name}"))
    }

    fn save() -> Result<Vec<u8>, String> {
        match STATE.lock().as_ref() {
            Some(state) => serde_json::to_vec(state).map_err(|e| e.to_string()),
            None => Ok(Vec::new()),
        }
    }

    fn restore(bytes: Vec<u8>) -> Result<(), String> {
        *STATE.lock() = if bytes.is_empty() {
            None
        } else {
            Some(State::decode(&bytes)?)
        };
        Ok(())
    }

    fn evict(block: BlockInstance) -> Result<(), String> {
        VIEWS.lock().retain(|v| !same_view(v, &block));
        Ok(())
    }
}

export!(Inspector);

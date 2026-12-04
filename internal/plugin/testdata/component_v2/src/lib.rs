// Build with cargo build --locked --release --target wasm32-wasip2.
// Copy the resulting component_v2.wasm beside Cargo.toml.
wit_bindgen::generate!({
    path: "../../hostapiv2/mako.wit",
    world: "plugin",
});

use exports::mako::plugin::guest::Guest;
use mako::plugin::{jobs, log, storage, types::*, window};

struct Fixture;

fn effects() -> EffectsEnvelope {
    EffectsEnvelope {
        output: Vec::new(),
        refresh: None,
        reloads: Vec::new(),
        subscribes: Vec::new(),
        logs: Vec::new(),
    }
}

fn failure<T>(result: Result<T, HostError>, code: ErrorCode) -> Result<HostError, String> {
    match result {
        Err(error) if error.code == code => Ok(error),
        Err(error) => Err(format!("unexpected host error: {error:?}")),
        Ok(_) => Err("expected host error".into()),
    }
}

impl Guest for Fixture {
    fn plugin_events(
        ctx: ScopeContext,
        events: Vec<PluginEvent>,
    ) -> Result<EffectsEnvelope, String> {
        if ctx.scope != "project:p"
            || ctx.locale != "ko"
            || !ctx.standalone
            || ctx.tab_instance.as_deref() != Some("tab-1")
            || ctx.tab_params_json.as_deref() != Some(r#"{"view":"diff"}"#)
            || ctx.roots != ["/repo"]
            || ctx.folders != ["/repo/src"]
            || ctx.project_name != "Project"
            || ctx.space_name != "Space"
        {
            return Err("unexpected scope context".into());
        }
        let mut result = effects();
        for ev in events {
            let message = match ev.payload {
                PluginEventPayload::JobCompleted(Job {
                    kind: JobKind::Git,
                    status: JobStatus::Completed,
                    result: Some(JobResult::Git(git)),
                    ..
                }) => git.output,
                PluginEventPayload::SessionTurnCompleted(turn) => turn.turn_id,
                PluginEventPayload::GitChanged(change) => change.paths.join(","),
                _ => return Err("unexpected payload or terminal job result".into()),
            };
            result.logs.push(WriteRequest {
                level: LogLevel::Info,
                message,
            });
        }

        let response = jobs::get_job(&GetJobRequest {
            job_id: "queued".into(),
        })
        .map_err(|e| e.message)?;
        match response.job {
            Some(Job {
                kind: JobKind::AgentAsk,
                status: JobStatus::PendingApproval,
                result: None,
                job_id,
                ..
            }) => result.output = job_id.into_bytes(),
            _ => return Err("expected a pending job without a result".into()),
        }

        let denied = failure(
            storage::get_item(&GetItemRequest {
                key: "test".into(),
                scope: "project".into(),
            }),
            ErrorCode::PermissionDenied,
        )?;
        let limited = failure(
            log::write(&WriteRequest {
                level: LogLevel::Warn,
                message: "check budget".into(),
            }),
            ErrorCode::RateLimited,
        )?;
        let gesture = failure(
            window::copy_text(&CopyTextRequest {
                text: "copy".into(),
            }),
            ErrorCode::GestureRequired,
        )?;
        result.refresh = Some(limited.retry_after_ms.ok_or("missing retry delay")?);
        for e in [denied, limited, gesture] {
            result.logs.push(WriteRequest {
                level: LogLevel::Debug,
                message: e.reason,
            });
        }
        Ok(result)
    }

    fn activate() -> Result<EffectsEnvelope, String> {
        Ok(effects())
    }
    fn load(_: ScopeContext, _: BlockInstance) -> Result<EffectsEnvelope, String> {
        Ok(effects())
    }
    fn render(_: ScopeContext, _: BlockInstance) -> Result<EffectsEnvelope, String> {
        Ok(effects())
    }
    fn event(
        _: ScopeContext,
        _: BlockInstance,
        _: String,
        _: Vec<String>,
        _: Vec<(String, String)>,
    ) -> Result<EffectsEnvelope, String> {
        Ok(effects())
    }
    fn command(_: ScopeContext, _: String, _: String) -> Result<EffectsEnvelope, String> {
        Ok(effects())
    }
    fn call_tool(_: ScopeContext, _: String, _: Vec<u8>) -> Result<EffectsEnvelope, String> {
        Ok(effects())
    }
    fn save() -> Result<Vec<u8>, String> {
        Ok(vec![])
    }
    fn restore(_: Vec<u8>) -> Result<(), String> {
        Ok(())
    }
    fn evict(_: BlockInstance) -> Result<(), String> {
        Ok(())
    }
}

export!(Fixture);

use alloc::{
    format,
    string::{String, ToString},
    vec,
    vec::Vec,
};
use core::fmt::Write;

use serde::{Deserialize, Deserializer, Serialize};
use sha2::{Digest, Sha256};

pub const MIN_LIMIT: u32 = 1_000;
pub const MAX_LIMIT: u32 = 50_000;
const HISTORY_SIZE: usize = 8;

#[derive(Clone, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Run {
    pub run: u64,
    pub limit: u32,
    pub prime_count: u32,
    pub largest_prime: u32,
    pub digest: String,
}

#[derive(Clone, Serialize, Deserialize)]
pub struct State {
    pub limit: u32,
    #[serde(deserialize_with = "read_runs")]
    pub runs: Vec<Run>,
}

// The Go inspector stored an empty history as JSON null.
fn read_runs<'de, D: Deserializer<'de>>(d: D) -> Result<Vec<Run>, D::Error> {
    Ok(Option::deserialize(d)?.unwrap_or_default())
}

impl Default for State {
    fn default() -> Self {
        Self {
            limit: 10_000,
            runs: Vec::new(),
        }
    }
}

impl State {
    pub fn decode(bytes: &[u8]) -> Result<Self, String> {
        let mut state: Self =
            serde_json::from_slice(bytes).map_err(|e| format!("Read inspector state: {e}"))?;
        state.limit = state.limit.clamp(MIN_LIMIT, MAX_LIMIT);
        // Early versions reused run numbers once the history filled up.
        let mut previous = 0;
        for record in &mut state.runs {
            if record.run <= previous {
                record.run = next_number(previous)?;
            }
            previous = record.run;
        }
        state
            .runs
            .drain(..state.runs.len().saturating_sub(HISTORY_SIZE));
        Ok(state)
    }

    pub fn compute(&mut self) -> Result<Run, String> {
        let run = next_number(self.runs.last().map_or(0, |r| r.run))?;
        let limit = self.limit as usize;
        let mut composite = vec![false; limit + 1];
        let mut prime_count = 0;
        let mut largest_prime = 0;
        let mut hash = Sha256::new();
        let mut decimal = String::new();
        for p in 2..=limit {
            if composite[p] {
                continue;
            }
            prime_count += 1;
            largest_prime = p as u32;
            decimal.clear();
            write!(decimal, "{p},").expect("writing to String is infallible");
            hash.update(decimal.as_bytes());
            if p <= limit / p {
                for multiple in (p * p..=limit).step_by(p) {
                    composite[multiple] = true;
                }
            }
        }

        if self.runs.len() == HISTORY_SIZE {
            self.runs.remove(0);
        }
        let record = Run {
            run,
            limit: self.limit,
            prime_count,
            largest_prime,
            digest: format!("{:x}", hash.finalize()),
        };
        self.runs.push(record.clone());
        Ok(record)
    }
}

fn next_number(previous: u64) -> Result<u64, String> {
    previous
        .checked_add(1)
        .ok_or_else(|| "Run number exhausted".to_string())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn legacy_empty_history_runs_at_the_maximum_limit() {
        let mut state = State::decode(br#"{"limit":50000,"runs":null,"lastMsg":""}"#).unwrap();
        state.compute().unwrap();
        let run = &state.runs[0];
        assert_eq!(
            (run.run, run.prime_count, run.largest_prime),
            (1, 5133, 49999)
        );
        assert_eq!(
            run.digest,
            "f31d9825fa784287a66cf3228a6696332b8052c680cc3cb53a78d22f283e8d2b"
        );
    }

    #[test]
    fn duplicate_legacy_run_numbers_remain_unique_after_rollover() {
        let record = serde_json::json!({"run":9,"limit":1000,"primeCount":168,"largestPrime":997,"digest":""});
        let saved = serde_json::json!({"limit":1000,"runs":vec![record;8]});
        let mut state = State::decode(saved.to_string().as_bytes()).unwrap();
        state.compute().unwrap();
        let numbers: Vec<_> = state.runs.iter().map(|r| r.run).collect();
        assert_eq!(numbers, [10, 11, 12, 13, 14, 15, 16, 17]);
    }
}

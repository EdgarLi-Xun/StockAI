package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// LegacySchema matches backend/db.py SCHEMA verbatim (local + shared market tables).
const LegacySchema = `
PRAGMA journal_mode=WAL;
PRAGMA foreign_keys=ON;
CREATE TABLE IF NOT EXISTS migrations(version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS settings(key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS instruments(
 id TEXT PRIMARY KEY, symbol TEXT NOT NULL, market TEXT NOT NULL, name TEXT NOT NULL,
 asset_class TEXT NOT NULL, group_name TEXT NOT NULL, pinned INTEGER NOT NULL DEFAULT 0,
 watched INTEGER NOT NULL DEFAULT 1, status TEXT NOT NULL DEFAULT 'unknown',
 risk_flag TEXT NOT NULL DEFAULT 'unknown', verified_at TEXT, source_url TEXT,
 rules_json TEXT NOT NULL, evidence_json TEXT NOT NULL DEFAULT '{}', UNIQUE(market,symbol));
CREATE TABLE IF NOT EXISTS bars(
 instrument_id TEXT NOT NULL REFERENCES instruments(id), timeframe TEXT NOT NULL,
 ts TEXT NOT NULL, open REAL NOT NULL, high REAL NOT NULL, low REAL NOT NULL,
 close REAL NOT NULL, volume REAL NOT NULL, amount REAL, adjustment TEXT NOT NULL,
 source TEXT NOT NULL, source_url TEXT NOT NULL, fetched_at TEXT NOT NULL,
 quality TEXT NOT NULL DEFAULT 'valid', metadata_json TEXT NOT NULL DEFAULT '{}',
 PRIMARY KEY(instrument_id,timeframe,ts));
CREATE TABLE IF NOT EXISTS market_quotes(
 instrument_id TEXT PRIMARY KEY REFERENCES instruments(id), payload_json TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS research_context(
 id TEXT PRIMARY KEY,category TEXT NOT NULL,instrument_id TEXT,payload_json TEXT NOT NULL,
 source TEXT NOT NULL,source_url TEXT NOT NULL,as_of TEXT NOT NULL,fetched_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS risk_events(
 id INTEGER PRIMARY KEY, instrument_id TEXT NOT NULL REFERENCES instruments(id),
 event_type TEXT NOT NULL, severity TEXT NOT NULL, title TEXT NOT NULL,
 source_url TEXT NOT NULL, verified_at TEXT NOT NULL, payload_json TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS calendar(day TEXT PRIMARY KEY, source TEXT NOT NULL, fetched_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS jobs(
 id TEXT PRIMARY KEY, logical_key TEXT NOT NULL UNIQUE, kind TEXT NOT NULL,
 status TEXT NOT NULL, started_at TEXT, finished_at TEXT, attempts INTEGER NOT NULL DEFAULT 0,
 error TEXT, result_json TEXT, created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS job_logs(
 id INTEGER PRIMARY KEY, job_id TEXT REFERENCES jobs(id), ts TEXT NOT NULL, level TEXT NOT NULL, message TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS reports(
 id TEXT PRIMARY KEY, logical_key TEXT NOT NULL UNIQUE, job_id TEXT REFERENCES jobs(id),
 mode TEXT NOT NULL, report_date TEXT NOT NULL, generated_at TEXT NOT NULL,
 payload_json TEXT NOT NULL, markdown_path TEXT NOT NULL, html_path TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS candidates(
 report_id TEXT NOT NULL REFERENCES reports(id), instrument_id TEXT NOT NULL REFERENCES instruments(id),
 payload_json TEXT NOT NULL, PRIMARY KEY(report_id,instrument_id));
CREATE TABLE IF NOT EXISTS accounts(
 id TEXT PRIMARY KEY, name TEXT NOT NULL, initial_cash TEXT NOT NULL, cash TEXT NOT NULL,
 created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS orders(
 id TEXT PRIMARY KEY, client_key TEXT NOT NULL UNIQUE, account_id TEXT NOT NULL REFERENCES accounts(id),
 instrument_id TEXT NOT NULL REFERENCES instruments(id), side TEXT NOT NULL,
 quantity INTEGER NOT NULL, limit_price TEXT NOT NULL, stop_loss TEXT,
 status TEXT NOT NULL, created_at TEXT NOT NULL, filled_at TEXT, fill_price TEXT,
 fees TEXT, cost TEXT, source_ts TEXT, reason TEXT, rules_json TEXT NOT NULL, fees_json TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS lots(
 id TEXT PRIMARY KEY, account_id TEXT NOT NULL REFERENCES accounts(id),
 instrument_id TEXT NOT NULL REFERENCES instruments(id), quantity INTEGER NOT NULL,
 cost TEXT NOT NULL, acquired_day TEXT NOT NULL, settlement_days INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS ledger(
 id INTEGER PRIMARY KEY, account_id TEXT NOT NULL REFERENCES accounts(id), order_id TEXT UNIQUE REFERENCES orders(id),
 ts TEXT NOT NULL, delta TEXT NOT NULL, balance TEXT NOT NULL, description TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS equity_snapshots(
 account_id TEXT NOT NULL REFERENCES accounts(id), ts TEXT NOT NULL, equity TEXT NOT NULL,
 PRIMARY KEY(account_id,ts));
CREATE TABLE IF NOT EXISTS price_rules(
 id TEXT PRIMARY KEY, account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
 instrument_id TEXT NOT NULL REFERENCES instruments(id), kind TEXT NOT NULL, params_json TEXT NOT NULL,
 status TEXT NOT NULL, armed_at TEXT NOT NULL, expires_on TEXT, max_orders INTEGER NOT NULL,
 success_count INTEGER NOT NULL DEFAULT 0, source_kind TEXT NOT NULL, source_id TEXT,
 source_note TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS price_rule_events(
 id TEXT PRIMARY KEY, account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
 price_rule_id TEXT NOT NULL REFERENCES price_rules(id) ON DELETE CASCADE, bar_date TEXT NOT NULL,
 result TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '', order_id TEXT REFERENCES orders(id) ON DELETE SET NULL,
 UNIQUE(price_rule_id, bar_date));
CREATE TABLE IF NOT EXISTS backtest_runs(
 id TEXT PRIMARY KEY, created_at TEXT NOT NULL, params_json TEXT NOT NULL, result_json TEXT NOT NULL,
 data_hash TEXT NOT NULL, strategy_version TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS notifications(
 id INTEGER PRIMARY KEY, ts TEXT NOT NULL, level TEXT NOT NULL, message TEXT NOT NULL, read INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS ix_bars_time ON bars(instrument_id,timeframe,ts DESC);
CREATE TABLE IF NOT EXISTS ideas(
 id TEXT PRIMARY KEY, instrument_id TEXT NOT NULL, sentence TEXT NOT NULL,
 entry TEXT NOT NULL, exit_rule TEXT NOT NULL, wrong TEXT NOT NULL,
 counterparty TEXT NOT NULL, parameters_json TEXT NOT NULL, max_risk TEXT NOT NULL,
 sensitive_to TEXT NOT NULL DEFAULT '', source_url TEXT NOT NULL DEFAULT '',
 source_time TEXT NOT NULL DEFAULT '', source_text TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS context_snapshots(
 day TEXT PRIMARY KEY, payload_json TEXT NOT NULL, fetched_at TEXT NOT NULL);
`

// CloudSchema matches backend/cloud/store.py SCHEMA verbatim.
const CloudSchema = `
CREATE TABLE IF NOT EXISTS cloud_meta(key TEXT PRIMARY KEY,value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS users(
 id TEXT PRIMARY KEY,email TEXT NOT NULL UNIQUE,password_hash TEXT NOT NULL,role TEXT NOT NULL CHECK(role IN ('admin','user')),
 status TEXT NOT NULL CHECK(status IN ('pending','active','disabled')),verified_at TEXT,created_at TEXT NOT NULL,last_dispatch_at TEXT);
CREATE TABLE IF NOT EXISTS sessions(
 token_hash TEXT PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,csrf_hash TEXT NOT NULL,
 expires_at TEXT NOT NULL,revoked_at TEXT,created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS invitations(
 id TEXT PRIMARY KEY,code_hash TEXT NOT NULL UNIQUE,created_by TEXT NOT NULL REFERENCES users(id),created_at TEXT NOT NULL,
 expires_at TEXT NOT NULL,revoked_at TEXT,used_by TEXT,used_at TEXT);
CREATE TABLE IF NOT EXISTS auth_tokens(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,purpose TEXT NOT NULL,
 token_hash TEXT NOT NULL UNIQUE,expires_at TEXT NOT NULL,consumed_at TEXT,created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS rate_limits(key TEXT PRIMARY KEY,window_start REAL NOT NULL,hits INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS mail_outbox(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,purpose TEXT NOT NULL,
 payload_json TEXT,state TEXT NOT NULL,attempts INTEGER NOT NULL DEFAULT 0,next_at TEXT NOT NULL,
 expires_at TEXT NOT NULL,error_code TEXT,created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS user_settings(
 user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,payload_json TEXT NOT NULL,default_profile_id TEXT);
CREATE TABLE IF NOT EXISTS user_schedule_checks(
 user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,checked_day TEXT NOT NULL,
 morning_time TEXT,closing_time TEXT,weekly_time TEXT);
CREATE TABLE IF NOT EXISTS workspace_setup(
 user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,source TEXT NOT NULL,updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS user_watchlist(
 user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,instrument_id TEXT NOT NULL REFERENCES instruments(id),
 group_name TEXT NOT NULL,pinned INTEGER NOT NULL DEFAULT 0,created_at TEXT NOT NULL,
 cost_price TEXT,quantity INTEGER,PRIMARY KEY(user_id,instrument_id));
CREATE TABLE IF NOT EXISTS model_profiles(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,name TEXT NOT NULL,
 current_version INTEGER NOT NULL,active INTEGER NOT NULL DEFAULT 1,needs_reconnect INTEGER NOT NULL DEFAULT 0,created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS model_credentials(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,profile_id TEXT NOT NULL REFERENCES model_profiles(id) ON DELETE CASCADE,
 envelope_json TEXT,key_hint TEXT NOT NULL,revoked_at TEXT,created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS model_profile_versions(
 profile_id TEXT NOT NULL REFERENCES model_profiles(id) ON DELETE CASCADE,version INTEGER NOT NULL,
 provider TEXT NOT NULL,region TEXT NOT NULL,base_url TEXT NOT NULL,model TEXT NOT NULL,
 credential_id TEXT REFERENCES model_credentials(id),allow_summary INTEGER NOT NULL,allow_trades INTEGER NOT NULL,created_at TEXT NOT NULL,
 PRIMARY KEY(profile_id,version));
CREATE TABLE IF NOT EXISTS personal_jobs(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,logical_key TEXT NOT NULL,
 kind TEXT NOT NULL,target_date TEXT NOT NULL,status TEXT NOT NULL,automatic INTEGER NOT NULL DEFAULT 0,
 snapshot_json TEXT NOT NULL,lease_owner TEXT,lease_until TEXT,heartbeat_at TEXT,started_at TEXT,finished_at TEXT,
 error_code TEXT,result_json TEXT,created_at TEXT NOT NULL,run_attempts INTEGER NOT NULL DEFAULT 0,
 next_attempt_at TEXT,UNIQUE(user_id,logical_key));
CREATE TABLE IF NOT EXISTS personal_job_logs(
 id INTEGER PRIMARY KEY,job_id TEXT NOT NULL REFERENCES personal_jobs(id) ON DELETE CASCADE,ts TEXT NOT NULL,level TEXT NOT NULL,message TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS model_calls(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,job_id TEXT NOT NULL REFERENCES personal_jobs(id) ON DELETE CASCADE,
 profile_id TEXT NOT NULL,profile_version INTEGER NOT NULL,attempt INTEGER NOT NULL,phase TEXT NOT NULL,
 error_code TEXT,usage_json TEXT,provider_request_id TEXT,created_at TEXT NOT NULL,finished_at TEXT,
 UNIQUE(job_id,attempt));
CREATE TABLE IF NOT EXISTS report_series(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,kind TEXT NOT NULL,target_date TEXT NOT NULL,
 UNIQUE(user_id,kind,target_date));
CREATE TABLE IF NOT EXISTS personal_reports(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,series_id TEXT NOT NULL REFERENCES report_series(id) ON DELETE CASCADE,
 version INTEGER NOT NULL,parent_id TEXT,job_id TEXT REFERENCES personal_jobs(id) ON DELETE SET NULL,mode TEXT NOT NULL,
 report_date TEXT NOT NULL,generated_at TEXT NOT NULL,payload_json TEXT NOT NULL,markdown_path TEXT NOT NULL,html_path TEXT NOT NULL,
 UNIQUE(series_id,version),UNIQUE(id,user_id));
CREATE TABLE IF NOT EXISTS personal_candidates(
 report_id TEXT NOT NULL,user_id TEXT NOT NULL,instrument_id TEXT NOT NULL REFERENCES instruments(id),payload_json TEXT NOT NULL,
 PRIMARY KEY(report_id,instrument_id),FOREIGN KEY(report_id,user_id) REFERENCES personal_reports(id,user_id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS sim_accounts(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,name TEXT NOT NULL,initial_cash TEXT NOT NULL,cash TEXT NOT NULL,
 created_at TEXT NOT NULL,UNIQUE(id,user_id));
CREATE TABLE IF NOT EXISTS sim_orders(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL,client_key TEXT NOT NULL,account_id TEXT NOT NULL,instrument_id TEXT NOT NULL REFERENCES instruments(id),
 side TEXT NOT NULL,quantity INTEGER NOT NULL,limit_price TEXT NOT NULL,stop_loss TEXT,status TEXT NOT NULL,created_at TEXT NOT NULL,
 filled_at TEXT,fill_price TEXT,fees TEXT,cost TEXT,source_ts TEXT,reason TEXT,rules_json TEXT NOT NULL,fees_json TEXT NOT NULL,
 UNIQUE(user_id,client_key),UNIQUE(id,user_id),FOREIGN KEY(account_id,user_id) REFERENCES sim_accounts(id,user_id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS sim_lots(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL,account_id TEXT NOT NULL,instrument_id TEXT NOT NULL REFERENCES instruments(id),quantity INTEGER NOT NULL,
 cost TEXT NOT NULL,acquired_day TEXT NOT NULL,settlement_days INTEGER NOT NULL,
 FOREIGN KEY(account_id,user_id) REFERENCES sim_accounts(id,user_id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS sim_ledger(
 id INTEGER PRIMARY KEY,user_id TEXT NOT NULL,account_id TEXT NOT NULL,order_id TEXT,ts TEXT NOT NULL,delta TEXT NOT NULL,balance TEXT NOT NULL,description TEXT NOT NULL,
 UNIQUE(order_id),FOREIGN KEY(account_id,user_id) REFERENCES sim_accounts(id,user_id) ON DELETE CASCADE,
 FOREIGN KEY(order_id,user_id) REFERENCES sim_orders(id,user_id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS sim_equity(
 account_id TEXT NOT NULL,user_id TEXT NOT NULL,ts TEXT NOT NULL,equity TEXT NOT NULL,PRIMARY KEY(account_id,ts),
 FOREIGN KEY(account_id,user_id) REFERENCES sim_accounts(id,user_id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS sim_price_rules(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL,account_id TEXT NOT NULL,instrument_id TEXT NOT NULL REFERENCES instruments(id),
 kind TEXT NOT NULL,params_json TEXT NOT NULL,status TEXT NOT NULL,armed_at TEXT NOT NULL,expires_on TEXT,
 max_orders INTEGER NOT NULL,success_count INTEGER NOT NULL DEFAULT 0,source_kind TEXT NOT NULL,source_id TEXT,
 source_note TEXT NOT NULL DEFAULT '',created_at TEXT NOT NULL,UNIQUE(id,user_id),
 FOREIGN KEY(account_id,user_id) REFERENCES sim_accounts(id,user_id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS sim_price_rule_events(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL,account_id TEXT NOT NULL,price_rule_id TEXT NOT NULL,bar_date TEXT NOT NULL,
 result TEXT NOT NULL,reason TEXT NOT NULL DEFAULT '',order_id TEXT,UNIQUE(user_id,price_rule_id,bar_date),
 FOREIGN KEY(account_id,user_id) REFERENCES sim_accounts(id,user_id) ON DELETE CASCADE,
 FOREIGN KEY(price_rule_id,user_id) REFERENCES sim_price_rules(id,user_id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS personal_backtests(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,created_at TEXT NOT NULL,params_json TEXT NOT NULL,
 result_json TEXT NOT NULL,data_hash TEXT NOT NULL,strategy_version TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS personal_notifications(
 id INTEGER PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,ts TEXT NOT NULL,level TEXT NOT NULL,message TEXT NOT NULL,read INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS reauth_grants(
 token_hash TEXT PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,session_hash TEXT NOT NULL,
 purpose TEXT NOT NULL,resource_id TEXT NOT NULL,expires_at TEXT NOT NULL,consumed_at TEXT);
CREATE TABLE IF NOT EXISTS admin_actions(
 id INTEGER PRIMARY KEY,actor_id TEXT NOT NULL,action TEXT NOT NULL,target_id TEXT,ts TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS site_jobs(
 id TEXT PRIMARY KEY,logical_key TEXT NOT NULL UNIQUE,kind TEXT NOT NULL,status TEXT NOT NULL,created_at TEXT NOT NULL,
 started_at TEXT,finished_at TEXT,error_code TEXT,result_json TEXT,run_attempts INTEGER NOT NULL DEFAULT 0,next_attempt_at TEXT);
CREATE INDEX IF NOT EXISTS ix_owned_reports ON personal_reports(user_id,generated_at DESC);
CREATE INDEX IF NOT EXISTS ix_owned_jobs ON personal_jobs(user_id,status,created_at);
CREATE INDEX IF NOT EXISTS ix_dispatch ON personal_jobs(status,created_at);
CREATE INDEX IF NOT EXISTS ix_owned_orders ON sim_orders(user_id,status);
`

// ResearchSchema matches backend/cloud/research_schema.py SCHEMA verbatim.
const ResearchSchema = `
CREATE TABLE IF NOT EXISTS model_context_limits(
 profile_id TEXT NOT NULL,version INTEGER NOT NULL,context_window INTEGER NOT NULL,output_limit INTEGER NOT NULL,
 PRIMARY KEY(profile_id,version),FOREIGN KEY(profile_id,version) REFERENCES model_profile_versions(profile_id,version) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS research_objects(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,kind TEXT NOT NULL,
 version INTEGER NOT NULL,status TEXT NOT NULL,created_at TEXT NOT NULL,updated_at TEXT NOT NULL,payload_json TEXT NOT NULL,
 client_key TEXT,UNIQUE(id,user_id),UNIQUE(user_id,kind,client_key));
CREATE INDEX IF NOT EXISTS ix_research_list ON research_objects(user_id,kind,status,updated_at DESC);
CREATE TABLE IF NOT EXISTS research_versions(
 object_id TEXT NOT NULL,user_id TEXT NOT NULL,version INTEGER NOT NULL,created_at TEXT NOT NULL,payload_json TEXT NOT NULL,
 PRIMARY KEY(object_id,version),FOREIGN KEY(object_id,user_id) REFERENCES research_objects(id,user_id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS alert_state(
 rule_id TEXT PRIMARY KEY,user_id TEXT NOT NULL,rule_version INTEGER NOT NULL,last_valid INTEGER,last_fingerprint TEXT,
 last_trigger TEXT,last_evaluated TEXT,quality TEXT,details_json TEXT,
 FOREIGN KEY(rule_id,user_id) REFERENCES research_objects(id,user_id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS alert_events(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL,rule_id TEXT NOT NULL,rule_version INTEGER NOT NULL,event_key TEXT NOT NULL UNIQUE,
 triggered_at TEXT NOT NULL,state TEXT NOT NULL,facts_json TEXT NOT NULL,
 FOREIGN KEY(rule_id,user_id) REFERENCES research_objects(id,user_id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS alert_deliveries(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,event_ids_json TEXT NOT NULL,
 channel TEXT NOT NULL,state TEXT NOT NULL,attempts INTEGER NOT NULL DEFAULT 0,next_at TEXT NOT NULL,created_at TEXT NOT NULL,
 delivered_at TEXT,error_code TEXT,payload_json TEXT);
CREATE TABLE IF NOT EXISTS alert_delivery_events(event_id TEXT NOT NULL REFERENCES alert_events(id) ON DELETE CASCADE,
 channel TEXT NOT NULL,delivery_id TEXT NOT NULL REFERENCES alert_deliveries(id) ON DELETE CASCADE,PRIMARY KEY(event_id,channel));
CREATE TABLE IF NOT EXISTS journal_observations(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL,object_id TEXT NOT NULL,judgement_version INTEGER NOT NULL,calculation_version INTEGER NOT NULL,
 created_at TEXT NOT NULL,data_hash TEXT NOT NULL,payload_json TEXT NOT NULL,UNIQUE(object_id,judgement_version,data_hash),
 FOREIGN KEY(object_id,user_id) REFERENCES research_objects(id,user_id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS portfolio_valuations(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL,account_id TEXT NOT NULL,created_at TEXT NOT NULL,data_hash TEXT NOT NULL,payload_json TEXT NOT NULL,
 UNIQUE(account_id,data_hash),FOREIGN KEY(account_id,user_id) REFERENCES sim_accounts(id,user_id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS journal_observation_history(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL,object_id TEXT NOT NULL,judgement_version INTEGER NOT NULL,calculation_version INTEGER NOT NULL,
 created_at TEXT NOT NULL,data_hash TEXT NOT NULL,payload_json TEXT NOT NULL,UNIQUE(object_id,judgement_version,calculation_version),
 FOREIGN KEY(object_id,user_id) REFERENCES research_objects(id,user_id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS ix_journal_history ON journal_observation_history(user_id,object_id,judgement_version,calculation_version);
CREATE TABLE IF NOT EXISTS portfolio_valuation_history(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL,account_id TEXT NOT NULL,revision INTEGER NOT NULL,created_at TEXT NOT NULL,
 data_hash TEXT NOT NULL,payload_json TEXT NOT NULL,origin TEXT NOT NULL,UNIQUE(account_id,revision),
 FOREIGN KEY(account_id,user_id) REFERENCES sim_accounts(id,user_id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS ix_valuation_history ON portfolio_valuation_history(user_id,account_id,revision);
CREATE TABLE IF NOT EXISTS industry_classifications(
 instrument_id TEXT PRIMARY KEY REFERENCES instruments(id),industry TEXT NOT NULL,source_url TEXT NOT NULL,as_of TEXT NOT NULL,verified_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS market_sessions(
 market TEXT NOT NULL,day TEXT NOT NULL,open_at TEXT NOT NULL,close_at TEXT NOT NULL,source_url TEXT NOT NULL,fetched_at TEXT NOT NULL,
 PRIMARY KEY(market,day));
CREATE TABLE IF NOT EXISTS research_experiments(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,topic_id TEXT NOT NULL,client_key TEXT NOT NULL,
 fingerprint TEXT NOT NULL,status TEXT NOT NULL,attempt_no INTEGER,result_id TEXT,job_id TEXT,params_json TEXT NOT NULL,
 benchmark_json TEXT NOT NULL,snapshot_json TEXT,created_at TEXT NOT NULL,started_at TEXT,finished_at TEXT,error_code TEXT,parent_id TEXT,
 UNIQUE(user_id,client_key),FOREIGN KEY(topic_id,user_id) REFERENCES research_objects(id,user_id));
CREATE INDEX IF NOT EXISTS ix_experiments ON research_experiments(user_id,created_at DESC);
CREATE TABLE IF NOT EXISTS assistant_requests(
 id TEXT PRIMARY KEY,user_id TEXT NOT NULL,session_id TEXT NOT NULL,client_key TEXT NOT NULL,fingerprint TEXT NOT NULL,
 job_id TEXT,question TEXT NOT NULL,payload_json TEXT NOT NULL,status TEXT NOT NULL,created_at TEXT NOT NULL,updated_at TEXT NOT NULL,
 reply_json TEXT,error_code TEXT,checked_seq INTEGER NOT NULL DEFAULT 0,sensitivity_json TEXT NOT NULL,regenerate_of TEXT,
 UNIQUE(user_id,client_key),UNIQUE(id,user_id),FOREIGN KEY(session_id,user_id) REFERENCES research_objects(id,user_id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS ix_assistant_history ON assistant_requests(user_id,session_id,created_at);
CREATE TABLE IF NOT EXISTS assistant_chunks(
 request_id TEXT NOT NULL,user_id TEXT NOT NULL,seq INTEGER NOT NULL,payload_json TEXT NOT NULL,created_at TEXT NOT NULL,
 PRIMARY KEY(request_id,seq),FOREIGN KEY(request_id,user_id) REFERENCES assistant_requests(id,user_id) ON DELETE CASCADE);
INSERT OR IGNORE INTO cloud_meta VALUES('shared_research_revision','0');
CREATE TRIGGER IF NOT EXISTS research_bar_insert AFTER INSERT ON bars BEGIN UPDATE cloud_meta SET value=CAST(value AS INTEGER)+1 WHERE key='shared_research_revision'; END;
CREATE TRIGGER IF NOT EXISTS research_bar_update AFTER UPDATE ON bars BEGIN UPDATE cloud_meta SET value=CAST(value AS INTEGER)+1 WHERE key='shared_research_revision'; END;
CREATE TRIGGER IF NOT EXISTS research_bar_delete AFTER DELETE ON bars BEGIN UPDATE cloud_meta SET value=CAST(value AS INTEGER)+1 WHERE key='shared_research_revision'; END;
CREATE TRIGGER IF NOT EXISTS research_instrument_update AFTER UPDATE ON instruments BEGIN UPDATE cloud_meta SET value=CAST(value AS INTEGER)+1 WHERE key='shared_research_revision'; END;
CREATE TRIGGER IF NOT EXISTS research_calendar_insert AFTER INSERT ON calendar BEGIN UPDATE cloud_meta SET value=CAST(value AS INTEGER)+1 WHERE key='shared_research_revision'; END;
CREATE TRIGGER IF NOT EXISTS research_calendar_update AFTER UPDATE ON calendar BEGIN UPDATE cloud_meta SET value=CAST(value AS INTEGER)+1 WHERE key='shared_research_revision'; END;
CREATE TRIGGER IF NOT EXISTS research_calendar_delete AFTER DELETE ON calendar BEGIN UPDATE cloud_meta SET value=CAST(value AS INTEGER)+1 WHERE key='shared_research_revision'; END;
CREATE TRIGGER IF NOT EXISTS research_quote_insert AFTER INSERT ON market_quotes BEGIN UPDATE cloud_meta SET value=CAST(value AS INTEGER)+1 WHERE key='shared_research_revision'; END;
CREATE TRIGGER IF NOT EXISTS research_quote_update AFTER UPDATE ON market_quotes BEGIN UPDATE cloud_meta SET value=CAST(value AS INTEGER)+1 WHERE key='shared_research_revision'; END;
CREATE TRIGGER IF NOT EXISTS research_quote_delete AFTER DELETE ON market_quotes BEGIN UPDATE cloud_meta SET value=CAST(value AS INTEGER)+1 WHERE key='shared_research_revision'; END;
`

// SyncSchema matches backend/sync/schema.py SCHEMA verbatim.
const SyncSchema = `
CREATE TABLE IF NOT EXISTS sync_bindings(user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,space_id TEXT NOT NULL,device_id TEXT NOT NULL,backend TEXT NOT NULL,version INTEGER NOT NULL,payload_json TEXT NOT NULL,secret_json TEXT NOT NULL,status TEXT NOT NULL,automatic INTEGER NOT NULL DEFAULT 0,updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS sync_rows(user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,table_name TEXT NOT NULL,local_id TEXT NOT NULL,global_id TEXT NOT NULL,PRIMARY KEY(user_id,table_name,local_id),UNIQUE(user_id,table_name,global_id));
CREATE TABLE IF NOT EXISTS sync_dirty(user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,kind TEXT NOT NULL,local_id TEXT NOT NULL,revision INTEGER NOT NULL DEFAULT 1,PRIMARY KEY(user_id,kind,local_id));
CREATE TABLE IF NOT EXISTS sync_entities(user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,kind TEXT NOT NULL,object_id TEXT NOT NULL,local_id TEXT NOT NULL,heads_json TEXT NOT NULL,payload_json TEXT,projection_hash TEXT,deleted INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(user_id,kind,object_id));
CREATE TABLE IF NOT EXISTS sync_operations(user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,hash TEXT NOT NULL,op_id TEXT NOT NULL,object_id TEXT NOT NULL,kind TEXT NOT NULL,payload_json TEXT NOT NULL,cipher BLOB NOT NULL,state TEXT NOT NULL,created_at TEXT NOT NULL,PRIMARY KEY(user_id,hash),UNIQUE(user_id,op_id));
CREATE INDEX IF NOT EXISTS ix_sync_pending ON sync_operations(user_id,state,created_at);
CREATE TABLE IF NOT EXISTS sync_conflicts(id TEXT PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,kind TEXT NOT NULL,object_id TEXT NOT NULL,base_json TEXT,local_json TEXT,remote_json TEXT NOT NULL,heads_json TEXT NOT NULL,state TEXT NOT NULL,created_at TEXT NOT NULL,resolution_json TEXT);
CREATE INDEX IF NOT EXISTS ix_sync_conflicts ON sync_conflicts(user_id,state);
CREATE TABLE IF NOT EXISTS sync_pending(user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,hash TEXT NOT NULL,payload_json TEXT NOT NULL,reason TEXT NOT NULL,PRIMARY KEY(user_id,hash));
CREATE TABLE IF NOT EXISTS sync_inert_orders(order_id TEXT PRIMARY KEY REFERENCES sim_orders(id) ON DELETE CASCADE,user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS sync_profile_descriptions(user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,profile_id TEXT NOT NULL,payload_json TEXT NOT NULL,PRIMARY KEY(user_id,profile_id));
`

// HubSchema matches backend/hub/app.py SCHEMA verbatim.
const HubSchema = `
CREATE TABLE IF NOT EXISTS meta(key TEXT PRIMARY KEY,value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS users(id TEXT PRIMARY KEY,email TEXT UNIQUE NOT NULL,password_hash TEXT NOT NULL,active INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS sessions(hash TEXT PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id),expires TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS spaces(id TEXT PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id),created TEXT NOT NULL,deleted INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS devices(id TEXT PRIMARY KEY,user_id TEXT NOT NULL REFERENCES users(id),space_id TEXT NOT NULL REFERENCES spaces(id),name TEXT NOT NULL,hash TEXT UNIQUE NOT NULL,active INTEGER NOT NULL,generation INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS grants(id TEXT PRIMARY KEY,space_id TEXT NOT NULL,user_id TEXT NOT NULL,code_hash TEXT UNIQUE NOT NULL,nonce_hash TEXT NOT NULL,challenge TEXT,expires TEXT NOT NULL,used INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS files(space_id TEXT NOT NULL,path TEXT NOT NULL,hash TEXT NOT NULL,size INTEGER NOT NULL,sequence INTEGER NOT NULL,PRIMARY KEY(space_id,path));
CREATE TABLE IF NOT EXISTS applied(seq INTEGER PRIMARY KEY);
CREATE TABLE IF NOT EXISTS consumed_grants(id TEXT PRIMARY KEY);
CREATE TABLE IF NOT EXISTS limits(key TEXT PRIMARY KEY,start REAL NOT NULL,count INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS changes(seq INTEGER PRIMARY KEY,space_id TEXT NOT NULL,path TEXT NOT NULL,hash TEXT NOT NULL,size INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS changes_space ON changes(space_id,seq);
CREATE TABLE IF NOT EXISTS device_cursors(device_id TEXT PRIMARY KEY,cursor INTEGER NOT NULL);
`

type syncRoot struct {
	Table  string
	Kind   string
	Column string
}

// syncRoots matches backend/sync/schema.py ROOTS exactly.
var syncRoots = []syncRoot{
	{"user_watchlist", "watch", "instrument_id"},
	{"user_settings", "preferences", "user_id"},
	{"model_profiles", "profile", "id"},
	{"model_profile_versions", "profile", "profile_id"},
	{"personal_reports", "report", "id"},
	{"personal_candidates", "report", "report_id"},
	{"sim_accounts", "account", "id"},
	{"sim_orders", "account", "account_id"},
	{"sim_lots", "account", "account_id"},
	{"sim_ledger", "account", "account_id"},
	{"sim_equity", "account", "account_id"},
	{"portfolio_valuation_history", "account", "account_id"},
	{"sim_price_rules", "account", "account_id"},
	{"sim_price_rule_events", "account", "account_id"},
	{"personal_backtests", "backtest", "id"},
	{"research_experiments", "experiment", "id"},
	{"research_objects", "object", "id"},
	{"research_versions", "object", "object_id"},
	{"journal_observation_history", "object", "object_id"},
	{"alert_events", "object", "rule_id"},
	{"alert_state", "object", "rule_id"},
	{"assistant_requests", "object", "session_id"},
	{"alert_deliveries", "delivery", "id"},
	{"alert_delivery_events", "delivery", "delivery_id"},
}

const ResearchSchemaVersion = 2

// InstallSyncTriggers installs SyncSchema and all 72 sync_dirty triggers.
func InstallSyncTriggers(tx *sql.Tx) error {
	if _, err := tx.Exec(SyncSchema); err != nil {
		return err
	}
	actions := []string{"INSERT", "UPDATE", "DELETE"}
	for _, r := range syncRoots {
		for _, act := range actions {
			rowRef := "NEW"
			if act == "DELETE" {
				rowRef = "OLD"
			}
			var owner string
			switch r.Table {
			case "model_profile_versions":
				owner = fmt.Sprintf("(SELECT user_id FROM model_profiles WHERE id=%s.profile_id)", rowRef)
			case "alert_delivery_events":
				owner = fmt.Sprintf("(SELECT user_id FROM alert_deliveries WHERE id=%s.delivery_id)", rowRef)
			default:
				owner = fmt.Sprintf("%s.user_id", rowRef)
			}
			stmt := fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS sync_dirty_%s_%s AFTER %s ON %s BEGIN
				INSERT INTO sync_dirty(user_id,kind,local_id) SELECT %s,'%s',CAST(%s.%s AS TEXT) WHERE EXISTS(SELECT 1 FROM users WHERE id=%s)
				ON CONFLICT(user_id,kind,local_id) DO UPDATE SET revision=revision+1; END`,
				r.Table, strings.ToLower(act), act, r.Table, owner, r.Kind, rowRef, r.Column, owner)
			if _, err := tx.Exec(stmt); err != nil {
				return fmt.Errorf("sync trigger %s/%s: %w", r.Table, act, err)
			}
		}
	}
	_, err := tx.Exec(`INSERT OR IGNORE INTO cloud_meta VALUES('sync_schema_version','1')`)
	return err
}

// ProtectWriteCapability installs all 72 stockai_capability_* triggers matching backend/sync/schema.py protect().
func ProtectWriteCapability(tx *sql.Tx) error {
	actions := []string{"INSERT", "UPDATE", "DELETE"}
	for _, r := range syncRoots {
		for _, act := range actions {
			stmt := fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS stockai_capability_%s_%s BEFORE %s ON %s BEGIN
				SELECT CASE WHEN stockai_write_capability()<3 THEN RAISE(ABORT,'StockAI schema requires capability 3') END; END`,
				r.Table, strings.ToLower(act), act, r.Table)
			if _, err := tx.Exec(stmt); err != nil {
				return fmt.Errorf("capability trigger %s/%s: %w", r.Table, act, err)
			}
		}
	}
	_, err := tx.Exec(`INSERT OR REPLACE INTO cloud_meta VALUES('minimum_write_capability','3')`)
	return err
}

// UpgradeResearchSchema upgrades schema1 research tables to schema2 atomically inside tx.
func UpgradeResearchSchema(tx *sql.Tx) error {
	var curStr string
	err := tx.QueryRow(`SELECT value FROM cloud_meta WHERE key='research_schema_version'`).Scan(&curStr)
	curVer := 0
	if err == nil {
		_, _ = fmt.Sscanf(curStr, "%d", &curVer)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if curVer > ResearchSchemaVersion {
		return errors.New("研究数据版本较新，请使用匹配的应用版本")
	}
	if curVer == ResearchSchemaVersion {
		return nil
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO journal_observation_history SELECT * FROM journal_observations ORDER BY rowid`); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO portfolio_valuation_history
		SELECT id,user_id,account_id,ROW_NUMBER() OVER(PARTITION BY account_id ORDER BY rowid),
		created_at,data_hash,payload_json,'schema1' FROM portfolio_valuations ORDER BY rowid`); err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO cloud_meta VALUES('research_schema_version',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		fmt.Sprintf("%d", ResearchSchemaVersion))
	return err
}

func tableHasColumn(tx *sql.Tx, table, column string) (bool, error) {
	rows, err := tx.Query(fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

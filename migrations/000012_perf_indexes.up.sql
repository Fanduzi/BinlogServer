-- Additive performance indexes for high-TPS catalog queries, upload retry
-- lookups, global failure counting, and source switchover event reads.
-- Optional like 000010: schema floor stays 11.
CREATE INDEX idx_binlog_files_upload_state
  ON binlog_files (task_id, upload_state, state, sealed_at);

CREATE INDEX idx_binlog_files_global_upload_state
  ON binlog_files (upload_state);

CREATE INDEX idx_binlog_files_task_state_epoch
  ON binlog_files (task_id, state, epoch);

CREATE INDEX idx_task_events_task_type_id
  ON task_events (task_id, event_type, id);

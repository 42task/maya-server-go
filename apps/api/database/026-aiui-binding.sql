ALTER TABLE game_session ADD COLUMN aiui_app_id varchar(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'leqi-manufacturing';
ALTER TABLE game_secure_device_ticket ADD COLUMN aiui_app_id varchar(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'leqi-manufacturing';
ALTER TABLE game_secure_device_request ADD COLUMN aiui_app_id varchar(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'leqi-manufacturing';
ALTER TABLE game_device_binding
  ADD COLUMN aiui_app_id varchar(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'leqi-manufacturing',
  ADD UNIQUE KEY uq_device_app_owner (user_id, aiui_app_id),
  ADD UNIQUE KEY uq_device_app_identifier (device_hash, aiui_app_id),
  DROP INDEX uq_device_identifier,
  DROP INDEX uq_device_owner;

CREATE TABLE IF NOT EXISTS game_rokid_identity (
  account_hash char(64) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
  user_id bigint unsigned NOT NULL,
  created_at datetime(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  FOREIGN KEY (user_id) REFERENCES game_user(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE IF NOT EXISTS game_rokid_device (
  aiui_app_id varchar(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  device_hash char(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  binding_id char(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  account_hash char(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
  created_at datetime(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (aiui_app_id,device_hash),
  KEY ix_rokid_devices (account_hash,binding_id),
  FOREIGN KEY (binding_id) REFERENCES game_device_binding(id) ON DELETE CASCADE,
  FOREIGN KEY (account_hash) REFERENCES game_rokid_identity(account_hash)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

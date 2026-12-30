CREATE TABLE IF NOT EXISTS game_diezhan_call (
  id char(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
  appid varchar(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  dial_number char(8) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  writer_hash char(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  listener_id bigint unsigned NULL,
  listener_seen_at datetime(3) NULL,
  last_seq int unsigned NOT NULL DEFAULT 0,
  game_seconds int unsigned NOT NULL DEFAULT 0,
  created_at datetime(3) NOT NULL,
  expires_at datetime(3) NOT NULL,
  UNIQUE KEY uq_diezhan_number (appid,dial_number),
  KEY ix_diezhan_expiry (expires_at),
  FOREIGN KEY (listener_id) REFERENCES game_user(id) ON DELETE SET NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE IF NOT EXISTS game_diezhan_message (
  call_id char(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  seq int unsigned NOT NULL,
  body varchar(80) NOT NULL,
  PRIMARY KEY (call_id,seq),
  FOREIGN KEY (call_id) REFERENCES game_diezhan_call(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

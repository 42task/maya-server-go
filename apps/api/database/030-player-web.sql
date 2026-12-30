CREATE TABLE IF NOT EXISTS game_player_browser_session (
  token_hash char(64) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
  user_id bigint unsigned NOT NULL,
  expires_at datetime(3) NOT NULL,
  KEY ix_player_web_expiry (expires_at),
  FOREIGN KEY (user_id) REFERENCES game_user(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

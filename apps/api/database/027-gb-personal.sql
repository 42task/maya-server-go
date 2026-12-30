ALTER TABLE game_admin_login_challenge
  ADD COLUMN gb_binding_id char(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
  ADD COLUMN gb_only boolean NOT NULL DEFAULT FALSE;

CREATE TABLE IF NOT EXISTS gb_browser_session (
  token_hash char(64) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
  binding_id char(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  expires_at datetime(3) NOT NULL,
  KEY ix_gb_web_expiry (expires_at),
  FOREIGN KEY (binding_id) REFERENCES game_device_binding(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE IF NOT EXISTS gb_personal_cartridge LIKE gb_cartridge;

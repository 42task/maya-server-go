CREATE TABLE IF NOT EXISTS gb_cartridge (
  appid varchar(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  owner_id bigint unsigned NOT NULL,
  sha char(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  name varchar(48) NOT NULL,
  object_name varchar(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  byte_size int unsigned NOT NULL,
  sealed_key binary(60) NULL,
  updated_at datetime(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (appid,owner_id,sha),
  UNIQUE KEY uq_gb_object (appid,object_name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS gb_device (
  id char(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
  appid varchar(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  owner_id bigint unsigned NULL,
  token_hash char(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
  code_hash char(64) CHARACTER SET ascii COLLATE ascii_bin NULL UNIQUE,
  paired_at datetime(3) NULL,
  expires_at datetime(3) NOT NULL,
  KEY ix_gb_owner (appid,owner_id),
  KEY ix_gb_expiry (expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS gb_package (
  appid varchar(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  token_hash char(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  owner_id bigint unsigned NOT NULL,
  enabled boolean NOT NULL DEFAULT TRUE,
  PRIMARY KEY (appid,token_hash),
  KEY ix_gb_package_owner (appid,owner_id,enabled)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

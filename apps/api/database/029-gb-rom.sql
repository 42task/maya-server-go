CREATE TABLE IF NOT EXISTS gb_rom (
  appid varchar(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  sha char(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  md5 char(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  byte_size int unsigned NOT NULL,
  proof_hash char(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  object_name varchar(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  PRIMARY KEY (appid,sha),
  KEY ix_gb_md5 (appid,md5,byte_size),
  UNIQUE KEY uq_gb_rom_object (appid,object_name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

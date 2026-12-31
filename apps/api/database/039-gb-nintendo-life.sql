CREATE TABLE IF NOT EXISTS gb_nintendo_life (
  sha CHAR(64) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
  game_path VARCHAR(180) CHARACTER SET ascii NOT NULL,
  player_score DECIMAL(3,1) NOT NULL CHECK (player_score BETWEEN 1.0 AND 10.0),
  votes INT UNSIGNED NOT NULL CHECK (votes > 0),
  revision INT UNSIGNED NOT NULL
) ENGINE=InnoDB;

package migrations

import _ "embed"

//go:embed 001_init.sql
var InitSQL string

//go:embed 002_v2_features.sql
var V2SQL string

//go:embed 003_v22_features.sql
var V22SQL string

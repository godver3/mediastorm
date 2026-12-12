module novastream

go 1.26.12

require (
	github.com/google/uuid v1.6.0
	github.com/gorilla/mux v1.8.1
)

require (
	github.com/Max-Sum/base32768 v0.0.0-20230304063302-18e6ce5945fd
	github.com/ProtonMail/go-crypto v1.5.2
	github.com/acomagu/bufpipe v1.0.4
	github.com/avast/retry-go/v4 v4.7.0
	github.com/bodgit/sevenzip v1.6.5
	github.com/dlclark/regexp2 v1.12.0
	github.com/gabriel-vasile/mimetype v1.4.16
	github.com/getkin/kin-openapi v0.154.0
	github.com/go-pkgz/auth/v2 v2.1.2
	github.com/itsrenoria/ptt-go v1.0.1
	github.com/jackc/pgx/v5 v5.9.2
	github.com/javi11/nntppool/v2 v2.3.2
	github.com/javi11/nxg v0.1.0
	github.com/javi11/nzbparser v0.5.5
	github.com/javi11/rardecode/v2 v2.2.4
	github.com/javi11/rarlist v1.1.5
	github.com/libp2p/zeroconf/v2 v2.2.0
	github.com/mattn/go-sqlite3 v1.14.32
	github.com/mnightingale/rapidyenc v0.0.0-20251128204712-7aafef1eaf1c
	github.com/mozillazg/go-unidecode v0.2.0
	github.com/natefinch/lumberjack v2.0.0+incompatible
	github.com/pressly/goose/v3 v3.26.0
	github.com/rfjakob/eme v1.2.0
	github.com/sethvargo/go-password v0.4.0
	github.com/sourcegraph/conc v0.3.0
	github.com/spf13/afero v1.16.1
	github.com/stretchr/testify v1.12.1
	github.com/ulikunitz/xz v0.5.18
	go.uber.org/mock v0.6.0
	golang.org/x/crypto v0.61.0
	golang.org/x/image v0.49.0
	golang.org/x/net v0.65.0
	golang.org/x/sync v0.25.0
	golang.org/x/sys v0.51.0
	golang.org/x/text v0.45.0
	golang.org/x/time v0.16.0
	google.golang.org/protobuf v1.36.12
	gopkg.in/natefinch/lumberjack.v2 v2.2.1
)

require (
	github.com/andybalholm/brotli v1.2.7 // indirect
	github.com/bodgit/plumbing v1.3.0 // indirect
	github.com/bodgit/windows v1.0.1 // indirect
	github.com/cloudflare/circl v1.6.3 // indirect
	github.com/go-openapi/jsonpointer v0.22.5 // indirect
	github.com/go-openapi/swag/jsonname v0.25.5 // indirect
	github.com/golang-jwt/jwt/v5 v5.3.1 // indirect
	github.com/hashicorp/errwrap v1.0.0 // indirect
	github.com/hashicorp/go-multierror v1.1.1 // indirect
	github.com/hashicorp/golang-lru/v2 v2.0.7 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	github.com/klauspost/compress v1.20.2 // indirect
	github.com/mfridman/interpolate v0.0.2 // indirect
	github.com/miekg/dns v1.1.43 // indirect
	github.com/pierrec/lz4/v4 v4.1.27 // indirect
	github.com/santhosh-tekuri/jsonschema/v6 v6.0.3 // indirect
	github.com/sethvargo/go-retry v0.3.0 // indirect
	github.com/stangelandcl/ppmd v0.1.1 // indirect
	go.uber.org/multierr v1.11.0 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	go.yaml.in/yaml/v4 v4.0.0 // indirect
	go4.org v0.0.0-20260112195520-a5071408f32f // indirect
)

replace github.com/javi11/nntppool/v2 => ./third_party/nntppool

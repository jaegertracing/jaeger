module github.com/jaegertracing/jaeger

go 1.27.0

require (
	github.com/AfterShip/clickhouse-sql-parser v0.5.7
	github.com/ClickHouse/ch-go v0.76.0
	github.com/ClickHouse/clickhouse-go/v2 v2.51.0
	github.com/ag-ui-protocol/ag-ui/sdks/community/go v0.0.0-20260630145048-7479d97e25f6
	github.com/apache/cassandra-gocql-driver/v2 v2.1.2
	github.com/apache/thrift v0.25.0
	github.com/asaskevich/govalidator v0.0.0-20230301143203-a9d515a09cc2
	github.com/cenkalti/backoff/v7 v7.0.3
	github.com/coder/acp-go-sdk v0.13.5
	github.com/davecgh/go-spew v1.1.2-0.20180830191138-d8f796af33cc
	github.com/dgraph-io/badger/v4 v4.9.6
	github.com/elastic/elastic-transport-go/v8 v8.11.0
	github.com/elastic/go-elasticsearch/v9 v9.5.3
	github.com/go-logr/zapr v1.3.0
	github.com/gogo/googleapis v1.4.1
	github.com/gogo/protobuf v1.3.2
	github.com/google/gnostic-models v0.7.1
	github.com/google/uuid v1.6.0
	github.com/gorilla/handlers v1.5.2
	github.com/gorilla/websocket v1.5.4-0.20250319132907-e064f32e3674
	github.com/jaegertracing/jaeger-idl v0.14.0
	github.com/kr/pretty v0.3.1
	github.com/modelcontextprotocol/go-sdk v1.8.0
	github.com/open-telemetry/opentelemetry-collector-contrib/connector/spanmetricsconnector v0.166.0
	github.com/open-telemetry/opentelemetry-collector-contrib/exporter/kafkaexporter v0.166.0
	github.com/open-telemetry/opentelemetry-collector-contrib/exporter/prometheusexporter v0.166.0
	github.com/open-telemetry/opentelemetry-collector-contrib/extension/basicauthextension v0.166.0
	github.com/open-telemetry/opentelemetry-collector-contrib/extension/healthcheckv2extension v0.166.0
	github.com/open-telemetry/opentelemetry-collector-contrib/extension/pprofextension v0.166.0
	github.com/open-telemetry/opentelemetry-collector-contrib/extension/sigv4authextension v0.166.0
	github.com/open-telemetry/opentelemetry-collector-contrib/extension/storage v0.166.0
	github.com/open-telemetry/opentelemetry-collector-contrib/pkg/core/xidutils v0.166.0
	github.com/open-telemetry/opentelemetry-collector-contrib/pkg/pdatatest v0.166.0
	github.com/open-telemetry/opentelemetry-collector-contrib/pkg/translator/jaeger v0.166.0
	github.com/open-telemetry/opentelemetry-collector-contrib/processor/attributesprocessor v0.166.0
	github.com/open-telemetry/opentelemetry-collector-contrib/processor/filterprocessor v0.166.0
	github.com/open-telemetry/opentelemetry-collector-contrib/processor/tailsamplingprocessor v0.166.0
	github.com/open-telemetry/opentelemetry-collector-contrib/receiver/jaegerreceiver v0.166.0
	github.com/open-telemetry/opentelemetry-collector-contrib/receiver/kafkareceiver v0.166.0
	github.com/open-telemetry/opentelemetry-collector-contrib/receiver/zipkinreceiver v0.166.0
	github.com/pmezard/go-difflib v1.0.1-0.20181226105442-5d4384ee4fb2
	github.com/prometheus/client_golang v1.25.0
	github.com/prometheus/client_model v0.6.3
	github.com/prometheus/common v0.74.0
	github.com/spf13/afero v1.15.0
	github.com/spf13/cobra v1.10.2
	github.com/spf13/pflag v1.0.10
	github.com/spf13/viper v1.21.0
	github.com/stretchr/testify v1.12.1
	github.com/twmb/franz-go v1.22.3
	github.com/twmb/franz-go/pkg/kadm v1.20.0
	go.opentelemetry.io/collector/client v1.73.0
	go.opentelemetry.io/collector/component v1.73.0
	go.opentelemetry.io/collector/component/componentstatus v0.167.0
	go.opentelemetry.io/collector/component/componenttest v0.167.0
	go.opentelemetry.io/collector/config/configauth v1.73.0
	go.opentelemetry.io/collector/config/configgrpc v1.73.0
	go.opentelemetry.io/collector/config/confighttp v1.73.0
	go.opentelemetry.io/collector/config/confighttp/xconfighttp v0.167.0
	go.opentelemetry.io/collector/config/configmiddleware v1.73.0
	go.opentelemetry.io/collector/config/confignet v1.73.0
	go.opentelemetry.io/collector/config/configopaque v1.73.0
	go.opentelemetry.io/collector/config/configoptional v1.73.0
	go.opentelemetry.io/collector/config/configretry v1.73.0
	go.opentelemetry.io/collector/config/configtelemetry v0.167.0
	go.opentelemetry.io/collector/config/configtls v1.73.0
	go.opentelemetry.io/collector/confmap v1.73.0
	go.opentelemetry.io/collector/confmap/provider/envprovider v1.73.0
	go.opentelemetry.io/collector/confmap/provider/fileprovider v1.73.0
	go.opentelemetry.io/collector/confmap/provider/httpprovider v1.73.0
	go.opentelemetry.io/collector/confmap/provider/httpsprovider v1.73.0
	go.opentelemetry.io/collector/confmap/provider/yamlprovider v1.73.0
	go.opentelemetry.io/collector/connector v0.167.0
	go.opentelemetry.io/collector/connector/connectortest v0.167.0
	go.opentelemetry.io/collector/connector/forwardconnector v0.167.0
	go.opentelemetry.io/collector/consumer v1.73.0
	go.opentelemetry.io/collector/consumer/consumererror v0.167.0
	go.opentelemetry.io/collector/consumer/consumertest v0.167.0
	go.opentelemetry.io/collector/exporter v1.73.0
	go.opentelemetry.io/collector/exporter/debugexporter v0.167.0
	go.opentelemetry.io/collector/exporter/exporterhelper v0.167.0
	go.opentelemetry.io/collector/exporter/exportertest v0.167.0
	go.opentelemetry.io/collector/exporter/nopexporter v0.167.0
	go.opentelemetry.io/collector/exporter/otlpexporter v0.167.0
	go.opentelemetry.io/collector/exporter/otlphttpexporter v0.167.0
	go.opentelemetry.io/collector/extension v1.73.0
	go.opentelemetry.io/collector/extension/extensionauth v1.73.0
	go.opentelemetry.io/collector/extension/extensioncapabilities v0.167.0
	go.opentelemetry.io/collector/extension/zpagesextension v0.167.0
	go.opentelemetry.io/collector/featuregate v1.73.0
	go.opentelemetry.io/collector/otelcol v0.167.0
	go.opentelemetry.io/collector/pdata v1.73.0
	go.opentelemetry.io/collector/pdata/xpdata v0.167.0
	go.opentelemetry.io/collector/pipeline v1.73.0
	go.opentelemetry.io/collector/processor v1.73.0
	go.opentelemetry.io/collector/processor/batchprocessor v0.167.0
	go.opentelemetry.io/collector/processor/memorylimiterprocessor v0.167.0
	go.opentelemetry.io/collector/processor/processorhelper v0.167.0
	go.opentelemetry.io/collector/processor/processortest v0.167.0
	go.opentelemetry.io/collector/processor/queuebatchprocessor v0.167.0
	go.opentelemetry.io/collector/receiver v1.73.0
	go.opentelemetry.io/collector/receiver/nopreceiver v0.167.0
	go.opentelemetry.io/collector/receiver/otlpreceiver v0.166.0
	go.opentelemetry.io/collector/receiver/receivertest v0.167.0
	go.opentelemetry.io/collector/service v0.167.0
	go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc v0.73.0
	go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp v0.73.0
	go.opentelemetry.io/contrib/samplers/jaegerremote v0.39.0
	go.opentelemetry.io/otel v1.48.0
	go.opentelemetry.io/otel/exporters/otlp/otlptrace v1.48.0
	go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc v1.48.0
	go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp v1.48.0
	go.opentelemetry.io/otel/exporters/prometheus v0.70.0
	go.opentelemetry.io/otel/exporters/stdout/stdouttrace v1.48.0
	go.opentelemetry.io/otel/metric v1.48.0
	go.opentelemetry.io/otel/sdk v1.48.0
	go.opentelemetry.io/otel/sdk/metric v1.48.0
	go.opentelemetry.io/otel/trace v1.48.0
	go.opentelemetry.io/proto/otlp v1.11.1
	go.uber.org/automaxprocs v1.6.0
	go.uber.org/goleak v1.3.0
	go.uber.org/zap v1.28.0
	go.yaml.in/yaml/v3 v3.0.6
	golang.org/x/exp v0.0.0-20261204235906-32bfc6760be1
	golang.org/x/sys v0.50.0
	google.golang.org/genproto/googleapis/api v0.0.0-20261202194610-22e8acf14972
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261202194610-22e8acf14972
	google.golang.org/grpc v1.85.0
	google.golang.org/protobuf v1.36.12
)

require (
	cloud.google.com/go/auth v0.24.1-0.20261001053825-dbc26066f70a // indirect
	cloud.google.com/go/auth/oauth2adapt v0.3.0 // indirect
	cloud.google.com/go/compute/metadata v0.10.0 // indirect
	github.com/Azure/azure-sdk-for-go/sdk/azcore v1.23.3 // indirect
	github.com/Azure/azure-sdk-for-go/sdk/azidentity v1.15.0 // indirect
	github.com/Azure/azure-sdk-for-go/sdk/internal v1.13.0 // indirect
	github.com/AzureAD/microsoft-authentication-library-for-go v1.10.1 // indirect
	github.com/GehirnInc/crypt v0.0.0-20230320061759-8cc1b52080c5 // indirect
	github.com/Microsoft/go-winio v0.6.4 // indirect
	github.com/alecthomas/participle/v2 v2.1.4 // indirect
	github.com/alecthomas/units v0.0.0-20240927000941-0f3dac36c52b // indirect
	github.com/andybalholm/brotli v1.2.7 // indirect
	github.com/antchfx/xmlquery v1.5.2 // indirect
	github.com/antchfx/xpath v1.3.9 // indirect
	github.com/aws/aws-msk-iam-sasl-signer-go v1.0.4 // indirect
	github.com/aws/aws-sdk-go-v2 v1.49.0 // indirect
	github.com/aws/aws-sdk-go-v2/config v1.33.26 // indirect
	github.com/aws/aws-sdk-go-v2/credentials v1.21.7 // indirect
	github.com/aws/aws-sdk-go-v2/feature/ec2/imds v1.20.12 // indirect
	github.com/aws/aws-sdk-go-v2/internal/configsources v1.5.15 // indirect
	github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 v2.8.15 // indirect
	github.com/aws/aws-sdk-go-v2/internal/v4a v1.5.15 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding v1.13.27 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/presigned-url v1.14.15 // indirect
	github.com/aws/aws-sdk-go-v2/service/signin v1.14.3 // indirect
	github.com/aws/aws-sdk-go-v2/service/sso v1.39.8 // indirect
	github.com/aws/aws-sdk-go-v2/service/ssooidc v1.44.8 // indirect
	github.com/aws/aws-sdk-go-v2/service/sts v1.54.0 // indirect
	github.com/aws/smithy-go v1.28.13 // indirect
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/brunoscheufler/aws-ecs-metadata-go v0.0.0-20221221133751-67e37ae746cd // indirect
	github.com/cenkalti/backoff/v4 v4.3.0 // indirect
	github.com/cenkalti/backoff/v5 v5.0.3 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/cpuguy83/go-md2man/v2 v2.0.6 // indirect
	github.com/dennwc/varint v1.0.0 // indirect
	github.com/dgraph-io/ristretto/v2 v2.2.0 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/ebitengine/purego v0.11.3 // indirect
	github.com/elastic/go-grok v0.3.1 // indirect
	github.com/elastic/lunes v0.2.2 // indirect
	github.com/expr-lang/expr v1.17.8 // indirect
	github.com/felixge/httpsnoop v1.1.0 // indirect
	github.com/foxboron/go-tpm-keyfiles v0.0.0-20260902202739-8c9c2d1005f4 // indirect
	github.com/fsnotify/fsnotify v1.10.1 // indirect
	github.com/fxamacker/cbor/v2 v2.10.0 // indirect
	github.com/go-faster/city v1.0.1 // indirect
	github.com/go-faster/errors v0.8.0 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/go-ole/go-ole v1.3.0 // indirect
	github.com/go-viper/mapstructure/v2 v2.5.0 // indirect
	github.com/gobwas/glob v1.1.0 // indirect
	github.com/goccy/go-json v0.12.0 // indirect
	github.com/golang-jwt/jwt/v5 v5.3.1 // indirect
	github.com/golang/groupcache v0.0.0-20241129210726-2c02b8208cf8 // indirect
	github.com/golang/snappy v1.0.0 // indirect
	github.com/google/flatbuffers v25.2.10+incompatible // indirect
	github.com/google/go-tpm v0.9.9-0.20260124013517-8f8f42cba0de // indirect
	github.com/google/jsonschema-go v0.4.3 // indirect
	github.com/google/s2a-go v0.1.11 // indirect
	github.com/googleapis/enterprise-certificate-proxy v0.3.23 // indirect
	github.com/googleapis/gax-go/v2 v2.26.2 // indirect
	github.com/grafana/regexp v0.0.0-20250905093917-f7b3be9d1853 // indirect
	github.com/grpc-ecosystem/grpc-gateway/v2 v2.34.0 // indirect
	github.com/hashicorp/go-uuid v1.0.3 // indirect
	github.com/hashicorp/go-version v1.9.0 // indirect
	github.com/hashicorp/golang-lru v1.0.2 // indirect
	github.com/hashicorp/golang-lru/v2 v2.0.7 // indirect
	github.com/iancoleman/strcase v0.3.0 // indirect
	github.com/inconshreveable/mousetrap v1.1.0 // indirect
	github.com/jcmturner/aescts/v2 v2.0.0 // indirect
	github.com/jcmturner/dnsutils/v2 v2.0.0 // indirect
	github.com/jcmturner/gofork v1.7.6 // indirect
	github.com/jcmturner/gokrb5/v8 v8.4.4 // indirect
	github.com/jcmturner/rpc/v2 v2.0.3 // indirect
	github.com/jonboulle/clockwork v0.5.0 // indirect
	github.com/jpillora/backoff v1.0.0 // indirect
	github.com/json-iterator/go v1.1.12 // indirect
	github.com/klauspost/compress v1.20.5 // indirect
	github.com/klauspost/cpuid/v2 v2.3.0 // indirect
	github.com/knadh/koanf/maps v0.1.3 // indirect
	github.com/knadh/koanf/providers/confmap v1.0.1 // indirect
	github.com/knadh/koanf/v2 v2.4.1 // indirect
	github.com/kr/text v0.2.0 // indirect
	github.com/kylelemons/godebug v1.1.0 // indirect
	github.com/lightstep/go-expohisto v1.0.0 // indirect
	github.com/lufia/plan9stats v0.0.0-20260330125221-c963978e514e // indirect
	github.com/magefile/mage v1.15.0 // indirect
	github.com/mdlayher/socket v0.8.0 // indirect
	github.com/mdlayher/vsock v1.4.0 // indirect
	github.com/mitchellh/copystructure v1.2.0 // indirect
	github.com/mitchellh/reflectwalk v1.0.2 // indirect
	github.com/modern-go/concurrent v0.0.0-20180306012644-bacd9c7ef1dd // indirect
	github.com/modern-go/reflect2 v1.0.3-0.20250322232337-35a7c28c31ee // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/mwitkow/go-conntrack v0.0.0-20190716064945-2f068394615f // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/extension/encoding v0.166.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/extension/internal/basicauth v0.166.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/extension/internal/credentialsfile v0.166.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/extension/internal/secretprovider v0.166.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/internal/coreinternal v0.166.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/internal/filter v0.166.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/internal/healthcheck v0.166.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/internal/kafka v0.166.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/internal/pdatautil v0.166.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/pkg/batchpersignal v0.166.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/pkg/kafka/configkafka v0.166.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/pkg/kafka/topic v0.166.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/pkg/ottl v1.5.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/pkg/ottl/contexts/xprofile v0.166.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/pkg/ottl/xottl v0.166.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/pkg/resourcetotelemetry v0.166.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/pkg/sampling v0.166.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/pkg/status v0.166.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/pkg/translator/azure v0.166.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/pkg/translator/prometheus v0.166.0 // indirect
	github.com/open-telemetry/opentelemetry-collector-contrib/pkg/translator/zipkin v0.166.0 // indirect
	github.com/openzipkin/zipkin-go v0.4.3 // indirect
	github.com/pandatix/go-abnf v0.5.5 // indirect
	github.com/paulmach/orb v0.14.0 // indirect
	github.com/pelletier/go-toml/v2 v2.2.4 // indirect
	github.com/pierrec/lz4/v4 v4.1.35 // indirect
	github.com/pkg/browser v0.0.0-20240102092130-5ac0b6a4141c // indirect
	github.com/power-devops/perfstat v0.0.0-20260916203055-22a1a467d9f0 // indirect
	github.com/prometheus/client_golang/exp v0.0.0-20261019101427-217707f26b14 // indirect
	github.com/prometheus/otlptranslator v1.0.0 // indirect
	github.com/prometheus/procfs v0.23.0 // indirect
	github.com/prometheus/prometheus v0.316.0 // indirect
	github.com/prometheus/sigv4 v0.5.0 // indirect
	github.com/relvacode/iso8601 v1.8.3 // indirect
	github.com/rogpeppe/go-internal v1.14.1 // indirect
	github.com/rs/cors v1.11.1 // indirect
	github.com/russross/blackfriday/v2 v2.1.0 // indirect
	github.com/sagikazarmark/locafero v0.11.0 // indirect
	github.com/segmentio/asm v1.2.1 // indirect
	github.com/segmentio/encoding v0.5.4 // indirect
	github.com/shirou/gopsutil/v4 v4.26.11 // indirect
	github.com/shopspring/decimal v1.6.0 // indirect
	github.com/sirupsen/logrus v1.10.2 // indirect
	github.com/sourcegraph/conc v0.3.1-0.20240121214520-5f936abd7ae8 // indirect
	github.com/spf13/cast v1.10.0 // indirect
	github.com/stretchr/objx v0.8.0 // indirect
	github.com/subosito/gotenv v1.6.0 // indirect
	github.com/tg123/go-htpasswd v1.2.5 // indirect
	github.com/tklauser/go-sysconf v0.4.0 // indirect
	github.com/tklauser/numcpus v0.12.0 // indirect
	github.com/twmb/franz-go/pkg/kmsg v1.15.1 // indirect
	github.com/twmb/franz-go/pkg/sasl/kerberos v1.1.0 // indirect
	github.com/twmb/franz-go/plugin/kzap v1.1.2 // indirect
	github.com/twmb/murmur3 v1.2.2 // indirect
	github.com/ua-parser/uap-go v0.0.0-20251207011819-db9adb27a0b8 // indirect
	github.com/x448/float16 v0.8.4 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	github.com/yusufpapurcu/wmi v1.2.4 // indirect
	github.com/zeebo/xxh3 v1.1.0 // indirect
	go.opentelemetry.io/auto/sdk v1.2.2 // indirect
	go.opentelemetry.io/collector/config/configcompression v1.73.0 // indirect
	go.opentelemetry.io/collector/config/configstorage v0.167.0 // indirect
	go.opentelemetry.io/collector/confmap/xconfmap v0.167.0 // indirect
	go.opentelemetry.io/collector/connector/xconnector v0.167.0 // indirect
	go.opentelemetry.io/collector/consumer/consumererror/xconsumererror v0.167.0 // indirect
	go.opentelemetry.io/collector/consumer/xconsumer v0.167.0 // indirect
	go.opentelemetry.io/collector/exporter/exporterhelper/xexporterhelper v0.167.0 // indirect
	go.opentelemetry.io/collector/exporter/xexporter v0.167.0 // indirect
	go.opentelemetry.io/collector/extension/extensionmiddleware v0.167.0 // indirect
	go.opentelemetry.io/collector/extension/extensiontest v0.167.0 // indirect
	go.opentelemetry.io/collector/extension/xextension v0.167.0 // indirect
	go.opentelemetry.io/collector/internal/componentalias v0.167.0 // indirect
	go.opentelemetry.io/collector/internal/fanoutconsumer v0.167.0 // indirect
	go.opentelemetry.io/collector/internal/memorylimiter v0.167.0 // indirect
	go.opentelemetry.io/collector/internal/sharedcomponent v0.166.0 // indirect
	go.opentelemetry.io/collector/internal/statusutil v0.167.0 // indirect
	go.opentelemetry.io/collector/internal/telemetry v0.167.0 // indirect
	go.opentelemetry.io/collector/pdata/pprofile v0.167.0 // indirect
	go.opentelemetry.io/collector/pdata/testdata v0.167.0 // indirect
	go.opentelemetry.io/collector/pipeline/xpipeline v0.167.0 // indirect
	go.opentelemetry.io/collector/processor/processorhelper/xprocessorhelper v0.167.0 // indirect
	go.opentelemetry.io/collector/processor/xprocessor v0.167.0 // indirect
	go.opentelemetry.io/collector/receiver/receiverhelper v0.166.0 // indirect
	go.opentelemetry.io/collector/receiver/receiverhelper/xreceiverhelper v0.166.0 // indirect
	go.opentelemetry.io/collector/receiver/xreceiver v0.167.0 // indirect
	go.opentelemetry.io/collector/service/hostcapabilities v0.167.0 // indirect
	go.opentelemetry.io/contrib/bridges/otelzap v0.21.0 // indirect
	go.opentelemetry.io/contrib/detectors/aws/ec2/v2 v2.7.0 // indirect
	go.opentelemetry.io/contrib/detectors/aws/ecs v1.48.0 // indirect
	go.opentelemetry.io/contrib/detectors/aws/eks v1.48.0 // indirect
	go.opentelemetry.io/contrib/detectors/aws/lambda v0.73.0 // indirect
	go.opentelemetry.io/contrib/detectors/azure/azurevm v0.20.0 // indirect
	go.opentelemetry.io/contrib/detectors/gcp v1.48.0 // indirect
	go.opentelemetry.io/contrib/otelconf v0.28.0 // indirect
	go.opentelemetry.io/contrib/propagators/autoprop v0.73.0 // indirect
	go.opentelemetry.io/contrib/propagators/aws v1.48.0 // indirect
	go.opentelemetry.io/contrib/propagators/b3 v1.48.0 // indirect
	go.opentelemetry.io/contrib/propagators/jaeger v1.48.0 // indirect
	go.opentelemetry.io/contrib/propagators/ot v1.48.0 // indirect
	go.opentelemetry.io/contrib/zpages v0.72.0 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc v0.24.0 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp v0.24.0 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc v1.48.0 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp v1.48.0 // indirect
	go.opentelemetry.io/otel/exporters/stdout/stdoutlog v1.48.0 // indirect
	go.opentelemetry.io/otel/exporters/stdout/stdoutmetric v1.48.0 // indirect
	go.opentelemetry.io/otel/log v1.48.0 // indirect
	go.opentelemetry.io/otel/sdk/log v1.48.0 // indirect
	go.opentelemetry.io/otel/sdk/trace/x v0.1.1 // indirect
	go.opentelemetry.io/proto/slim/otlp v1.11.1 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	go.uber.org/multierr v1.11.0 // indirect
	go.yaml.in/yaml/v2 v2.4.5 // indirect
	go.yaml.in/yaml/v4 v4.0.0 // indirect
	golang.org/x/crypto v0.60.0 // indirect
	golang.org/x/net v0.64.0 // indirect
	golang.org/x/oauth2 v0.38.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/term v0.48.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	golang.org/x/time v0.16.0 // indirect
	gonum.org/v1/gonum v0.17.0 // indirect
	google.golang.org/api v0.305.0 // indirect
	gopkg.in/inf.v0 v0.9.1 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
	k8s.io/apimachinery v0.37.3 // indirect
	k8s.io/client-go v0.37.3 // indirect
	k8s.io/klog/v2 v2.140.0 // indirect
	k8s.io/kube-openapi v0.0.0-20260821135717-be32def86098 // indirect
	k8s.io/utils v0.0.0-20261203222508-229abab9d2c4 // indirect
	sigs.k8s.io/json v0.0.0-20260909141634-11ed52e25bc5 // indirect
	sigs.k8s.io/randfill v1.0.0 // indirect
	sigs.k8s.io/structured-merge-diff/v6 v6.4.2 // indirect
	sigs.k8s.io/yaml v1.6.0 // indirect
)

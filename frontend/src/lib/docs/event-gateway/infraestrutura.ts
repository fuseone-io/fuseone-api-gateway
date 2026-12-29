// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { DocArticle } from "../types"

export const infraestruturaArticle: DocArticle = {
  slug: "configuracao-infraestrutura",
  title: "Configuração da Infraestrutura",
  description:
    "Configure a infraestrutura Kafka, NATS e o Event Gateway para uso com o API Gateway.",
  icon: "Settings",
  tags: ["kafka", "nats", "configuração", "docker", "helm", "infraestrutura"],
  content: [
    {
      id: "docker-compose",
      title: "Docker Compose",
      body: `O API Gateway inclui configuração Docker Compose com profiles opcionais:

**Com Kafka:**

\`\`\`bash
docker compose --profile kafka up -d
\`\`\`

| Serviço | Imagem | Porta | Função |
|---------|--------|-------|--------|
| **zookeeper** | confluentinc/cp-zookeeper:7.6.0 | 2181 | Coordenação do cluster Kafka |
| **kafka** | confluentinc/cp-kafka:7.6.0 | 9092 | Broker Kafka |
| **event-gateway** | fuseone/event-gateway | 8090 | Mediação de protocolo |

**Com NATS:**

\`\`\`bash
docker compose --profile nats up -d
\`\`\`

| Serviço | Imagem | Porta | Função |
|---------|--------|-------|--------|
| **nats** | nats:2.10-alpine | 4222, 8222 | Servidor NATS (com JetStream habilitado) |
| **event-gateway** | fuseone/event-gateway | 8090 | Mediação de protocolo |

**Exemplo \`docker-compose.yml\` para NATS:**

\`\`\`yaml
nats:
  image: nats:2.10-alpine
  command: ["--js", "--sd", "/data", "-m", "8222"]
  ports:
    - "4222:4222"
    - "8222:8222"  # monitoring
  volumes:
    - nats-data:/data
  profiles:
    - nats
\`\`\`

> \`--js\` habilita JetStream, \`--sd /data\` configura o storage directory, \`-m 8222\` habilita o endpoint de monitoramento.

**Variáveis de ambiente do Event Gateway:**

| Variável | Padrão | Descrição |
|----------|--------|-----------|
| \`SERVER_PORT\` | \`8090\` | Porta HTTP do Event Gateway |
| \`DB_HOST\` | \`postgres\` | Host do PostgreSQL |
| \`DB_PORT\` | \`5432\` | Porta do PostgreSQL |
| \`DB_NAME\` | \`fuseone_gateway\` | Nome do banco de dados |
| \`DB_USER\` | \`gateway\` | Usuário do banco |
| \`DB_PASSWORD\` | \`gateway\` | Senha do banco |
| \`FUSEONE_EVENT_GATEWAY_KEY\` | — | **Obrigatória.** Chave que o API Gateway envia em toda requisição de Event API; o mesmo valor vai no serviço \`fuseone-gw\`. Mínimo de 32 caracteres (\`openssl rand -hex 32\`) |
| \`FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN\` | — | **Obrigatória.** Token que o backend envia aos endpoints operacionais (\`/internal/*\`: consumer groups, reload); o mesmo valor vai no backend. Mínimo de 32 caracteres e diferente da chave do Event Gateway |
| \`GATEWAY_CONFIG_KEY\` | — | A mesma do backend. Abre as credenciais das conexões e os secrets de webhook que o backend sela. Sem ela, conexões e webhooks com segredos selados não funcionam |
| \`WEBSOCKET_MAX_MESSAGE_BYTES\` | \`1048576\` | Tamanho máximo da mensagem WebSocket recebida (de 1 KiB a 64 MiB). Uma mensagem maior encerra a sessão com 1009. No \`config.yaml\`, \`server.websocket_max_message_bytes\` |
| \`FUSEONE_EVENT_GATEWAY_INTERNAL_URL\` | URL do Event Gateway | No Compose, use \`http://127.0.0.1:8090\` no backend executado no host. Recarregue o ambiente e reinicie o backend. As rotas do data plane continuam usando \`event-gateway:8090\` |
| \`SERVER_IDLE_TIMEOUT\` | \`120\` | Segundos que uma conexão HTTP ociosa fica aberta |
| \`SERVER_SHUTDOWN_SEC\` | \`30\` | Segundos para as requisições terminarem ao desligar |
| \`KAFKA_SSE_KEEPALIVE_MS\` | \`15000\` | Intervalo do keepalive dos streams SSE, de 1000 a 300000 |
| \`KAFKA_MAX_POLL_RECORDS\` | \`100\` | Registros que um consumidor Kafka pega por leitura, de 1 a 10000 |
| \`KAFKA_SESSION_TIMEOUT_MS\` | \`30000\` | Timeout de sessão dos grupos de consumo Kafka, de 1000 a 3600000 |
| \`KAFKA_HEARTBEAT_MS\` | \`3000\` | Intervalo de heartbeat dos grupos de consumo Kafka, menor que o timeout de sessão |
| \`KAFKA_MAX_MESSAGE_BYTES\` | \`1048576\` | Tamanho máximo do lote que o produtor Kafka envia, de 1024 a 67108864 |
| \`HTTP_MAX_BODY_BYTES\` | \`1048576\` | Tamanho máximo do body de um REST Produce, de 1024 a 67108864. As mensagens WebSocket seguem \`WEBSOCKET_MAX_MESSAGE_BYTES\` |
| \`HTTP_MAX_CONSUME_MESSAGES\` | \`1000\` | Maior \`max_messages\` que um REST Consume aceita, de 1 a 10000 |
| \`METRICS_PORT\` | \`9464\` | Porta das métricas Prometheus (\`/metrics\`, sem autenticação); \`0\` desliga. Diferente de \`SERVER_PORT\` |
| \`METRICS_RETENTION_DAYS\` | \`30\` | Dias que as amostras por minuto do console ficam guardadas, de 1 a 365 |
| \`METRICS_INSTANCE\` | nome do host | Nome das amostras desta réplica; no Kubernetes, o nome do pod |
| \`LOG_ACCESS\` | \`true\` | Uma linha de log por requisição |
| \`OTEL_EXPORTER_OTLP_ENDPOINT\` | — | Endpoint OTLP/HTTP dos traces (por exemplo \`http://otel-collector:4318\`); também é possível definir apenas \`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT\` |

Cada chave do \`config.yaml\` opcional (em \`/etc/event-gateway\`) também vem do ambiente, em maiúsculas e com \`_\` no lugar de \`.\`: \`kafka.sse_keepalive_ms\` é \`KAFKA_SSE_KEEPALIVE_MS\`. O Event Gateway não inicia com um valor fora da faixa.

> **Ao atualizar uma instalação sem a chave**, configure o mesmo valor no Event Gateway e nos data planes. Atualize o backend, reinicie os dois serviços com a chave e publique cada Event API novamente no ambiente de origem. As rotas antigas recebem 401 até a republicação.

**Health checks:** \`/health/live\` responde enquanto o processo atende HTTP. \`/health\` é a prontidão: responde 503 quando o PostgreSQL não responde, as regras de acesso ainda não carregaram ou nenhuma conexão em uso alcança seus brokers. Com várias conexões, uma fora do ar não tira o Event Gateway de serviço; a resposta conta as conexões alcançáveis.

> No Docker Compose, a porta 8090 fica só em \`127.0.0.1\`, para o backend local. Em produção, mantenha-a privada.

> O Event Gateway compartilha o mesmo PostgreSQL do backend. Ele lê as configs das Event APIs e das conexões e recebe notificações de mudança via \`LISTEN/NOTIFY\`, sem reinício.`,
    },
    {
      id: "helm",
      title: "Deploy com Helm",
      body: `Para Kubernetes, habilite o Event Gateway no Helm chart:

\`\`\`yaml
# values.yaml
eventGateway:
  enabled: true
  image:
    repository: devopsfuseone/fuseone-event-gateway
    tag: "latest"
  replicas: 2
  resources:
    requests:
      cpu: 50m
      memory: 64Mi
    limits:
      cpu: 500m
      memory: 256Mi
  service:
    type: ClusterIP
    port: 8090
\`\`\`

\`\`\`bash
helm upgrade --install fuseone ./charts/fuseone \\
  --set eventGateway.enabled=true \\
  --set eventGateway.secrets.gatewayKey=$(openssl rand -hex 32)
\`\`\`

O chart cria automaticamente:
- **Deployment** com liveness em \`/health/live\` e readiness em \`/health\`
- **Service** ClusterIP na porta 8090, e na 9464 para as métricas
- **ConfigMap** com variáveis do PostgreSQL
- **Secret** com credenciais do banco
- **Secret** \`<release>-event-gateway-key\` com a chave, lida pelo Event Gateway e pelos data planes (ou use \`eventGateway.secrets.gatewayKeySecret\` com um Secret seu, chave \`gateway-key\`). Data planes em outra release recebem o mesmo valor ou o mesmo Secret.
- **Secret** \`<release>-event-gateway-internal-token\` com o token operacional, gerado na primeira instalação e mantido nas atualizações, lido pelo Event Gateway e pelo backend (ou use \`eventGateway.secrets.internalToken\`, ou \`eventGateway.secrets.internalTokenSecret\` com um Secret seu, chave \`internal-token\`). Ferramentas que renderizam o chart sem acesso ao cluster (GitOps) geram um token novo a cada render: nelas, defina o valor ou o Secret.

> **NATS no Kubernetes:** Use o [NATS Helm chart oficial](https://github.com/nats-io/k8s/tree/main/helm/charts/nats) para deploy do servidor NATS. O Event Gateway se conecta via URL configurada na conexão do dashboard.`,
    },
    {
      id: "observabilidade",
      title: "Métricas, logs e traces",
      body: `**Métricas Prometheus.** Cada réplica expõe \`/metrics\` na porta \`METRICS_PORT\` (9464), num listener separado e sem autenticação: mantenha a porta privada. O API Gateway não publica essa porta. No Helm, o pod traz as anotações \`prometheus.io/*\`. Se o Service for \`LoadBalancer\` ou \`NodePort\`, as métricas ficam em um Service \`ClusterIP\` separado. Os contadores só crescem e a leitura não os zera. Todas as séries têm o rótulo \`event_api_id\`.

| Família | Tipo | O que mede |
|---------|------|------------|
| \`fuseone_event_gateway_produce_requests_total\` | counter | REST Produce enviados ao broker |
| \`fuseone_event_gateway_produce_errors_total\` | counter | REST Produce que o broker recusou ou não respondeu |
| \`fuseone_event_gateway_produce_duration_seconds\` | histogram | Tempo de resposta do broker a um REST Produce |
| \`fuseone_event_gateway_consume_requests_total\` | counter | Respostas REST Consume enviadas com sucesso até o \`Flush\` |
| \`fuseone_event_gateway_consume_messages_total\` | counter | Mensagens nessas respostas, mesmo se o commit posterior no broker falhar |
| \`fuseone_event_gateway_sse_sessions\` | gauge | Streams SSE abertos agora |
| \`fuseone_event_gateway_sse_sessions_total\` | counter | Streams SSE abertos |
| \`fuseone_event_gateway_sse_messages_total\` | counter | Mensagens enviadas por SSE |
| \`fuseone_event_gateway_websocket_sessions\` | gauge | Sessões WebSocket abertas agora |
| \`fuseone_event_gateway_websocket_sessions_total\` | counter | Sessões WebSocket abertas |
| \`fuseone_event_gateway_websocket_messages_total\` | counter | Mensagens WebSocket, por \`direction\`: \`in\` (publicadas pelo cliente) e \`out\` (entregues a ele) |
| \`fuseone_event_gateway_webhook_deliveries_total\` | counter | Entregas de webhook concluídas, por \`result\`: \`delivered\` ou \`failed\` (após a última tentativa) |
| \`fuseone_event_gateway_webhook_attempt_duration_seconds\` | histogram | Tempo de resposta do endpoint a cada tentativa |
| \`fuseone_event_gateway_broker_errors_total\` | counter | Falhas do broker, por \`operation\`: \`publish\` (REST Produce e publicação WebSocket), \`fetch\` (REST Consume) e \`subscribe\` (SSE e WebSocket) |
| \`fuseone_event_gateway_event_api_info\` | gauge | Vale 1 para cada Event API ativa carregada, mesmo se o provider ainda estiver indisponível, com os rótulos \`event_api\` (slug) e \`connection_type\` |

Os histogramas vão de 1 ms a 10 s. Para ver o slug junto da métrica, use \`event_api_info\`:

\`\`\`promql
sum by (event_api) (
  rate(fuseone_event_gateway_produce_requests_total[5m])
  * on (job, instance, event_api_id) group_left (event_api) fuseone_event_gateway_event_api_info
)
\`\`\`

Cada réplica expõe o seu \`event_api_info\`. Por isso o \`on\` inclui \`job\` e \`instance\`, os rótulos que o Prometheus dá a cada alvo coletado: só com \`event_api_id\`, duas réplicas fazem a consulta falhar.

**Resumo do console.** A página da Event API mostra as últimas 24 horas. Cada réplica grava uma amostra por minuto no PostgreSQL. Use um \`METRICS_INSTANCE\` distinto por réplica. Para SSE e WebSocket, o console soma as conexões abertas em todas as réplicas a cada minuto e mostra o pico de cada protocolo. Se uma gravação falha, os contadores pendentes ficam em memória até a próxima gravação bem-sucedida e podem se perder se o processo terminar. Cada réplica apaga as amostras mais antigas que \`METRICS_RETENTION_DAYS\` dias (30 por padrão) ao iniciar e a cada hora.

**Logs de acesso.** Cada requisição gera uma linha \`request\` com \`request_id\`, \`method\`, \`route\`, \`path\` (sem a query string), \`status\`, \`bytes\`, \`duration\` e \`remote_ip\`. O \`trace_id\` aparece quando há um contexto de trace válido, e o \`span_id\` quando o servidor grava o span. As sondas \`GET /health\` e \`GET /health/live\` não geram logs de acesso nem traces. O \`X-Request-ID\` do API Gateway é mantido quando tem até 128 caracteres ASCII visíveis, sem espaços. Caso contrário, o Event Gateway gera um novo. Uma sessão SSE ou WebSocket gera a linha ao terminar, com a duração da sessão. \`LOG_ACCESS=false\` desliga essas linhas.

**Traces.** O Event Gateway continua o trace do \`traceparent\` que o API Gateway envia. A requisição gera um span de servidor. O REST Produce gera um span filho \`send <tópico>\` e o REST Consume gera \`receive <tópico>\` para a chamada ao broker. Os spans saem por OTLP/HTTP quando \`OTEL_EXPORTER_OTLP_ENDPOINT\` (ou \`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT\`) está definida. \`OTEL_SDK_DISABLED=true\` desliga a gravação e a exportação mesmo com endpoint configurado. O SDK também lê \`OTEL_EXPORTER_OTLP_HEADERS\`, \`OTEL_TRACES_SAMPLER\` e \`OTEL_SERVICE_NAME\` (padrão \`fuseone-event-gateway\`). Por padrão, o Event Gateway segue a decisão de amostragem do API Gateway. Sem endpoint, nenhum span é gravado, mas o \`trace_id\` recebido continua no log de acesso.`,
    },
  ],
}

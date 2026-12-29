// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { DocArticle } from "../types"

export const eventApisArticle: DocArticle = {
  slug: "event-apis",
  title: "Event APIs",
  description:
    "Crie e gerencie Event APIs que expõem tópicos Kafka ou subjects NATS como endpoints REST, SSE e WebSocket.",
  icon: "Zap",
  tags: ["kafka", "nats", "event-api", "rest", "sse", "websocket", "deploy"],
  content: [
    {
      id: "criar-event-api",
      title: "Criando uma Event API",
      body: `Para criar uma Event API:

1. Acesse **Integrações > Event APIs** no menu lateral
2. Clique em **Criar Event API**
3. Preencha os campos:

| Campo | Obrigatório | Descrição |
|-------|-------------|-----------|
| **Nome** | Sim | Nome identificador (ex: "Pedidos") |
| **Slug** | Sim | Usado na URL pública (ex: \`orders\`) |
| **Conexão** | Sim | Selecione uma conexão Kafka ou NATS |
| **Tópico / Subject** | Sim | Nome do tópico Kafka (ex: \`prod.events.orders.v2\`) ou subject NATS (ex: \`orders.events\`) |
| **Context Path** | Não | Prefixo da URL (padrão: \`/events\`) |
| **Consumer Group Prefix** | Não | Prefixo para consumer groups (padrão: \`fuseone-eg\`) |
| **Auto Offset Reset** | Não | \`latest\` ou \`earliest\` (padrão: \`latest\`) |

4. Habilite os protocolos desejados (REST Produce, REST Consume, SSE, WebSocket, Webhook). Com WebSocket, escolha se as sessões podem publicar e quais origens de navegador são aceitas
5. Clique em **Salvar**

> **Slug vs Tópico:** O slug \`orders\` pode mapear para o tópico Kafka \`prod.events.orders.v2\` ou o subject NATS \`orders.events\`. O slug é usado na URL pública, desacoplando a nomenclatura interna.

> **NATS JetStream:** Ao usar uma conexão NATS com JetStream habilitado, o stream é criado automaticamente se não existir. O subject \`orders.events\` gera o stream \`ORDERS_EVENTS\`.`,
    },
    {
      id: "protocolos",
      title: "Protocolos Disponíveis",
      body: `Cada Event API pode habilitar um ou mais protocolos. Todos funcionam identicamente com Kafka e NATS:

| Protocolo | Método | Endpoint | Descrição |
|-----------|--------|----------|-----------|
| **REST Produce** | POST | \`/events/{slug}/produce\` | Produz uma mensagem |
| **REST Consume** | POST | \`/events/{slug}/consume\` | Consome um batch de mensagens |
| **SSE Stream** | GET | \`/events/{slug}/stream\` | Streaming contínuo via Server-Sent Events |
| **WebSocket** | GET | \`/events/{slug}/ws\` | Pub/sub bidirecional em tempo real |
| **Webhook** | — | — | Entrega push para URLs registradas via HTTP POST |

**REST Produce — Request:**

\`\`\`json
POST /events/orders/produce
{
  "key": "user-123",
  "value": "{\\"event\\": \\"order.created\\", \\"data\\": {...}}",
  "headers": { "source": "checkout-service" }
}
\`\`\`

**REST Produce — Response (201):**

\`\`\`json
{
  "data": {
    "partition": 0,
    "offset": 42,
    "timestamp": "2024-01-15T10:30:00.123Z"
  }
}
\`\`\`

Envie um único objeto JSON em UTF-8. O limite do corpo é \`HTTP_MAX_BODY_BYTES\` (padrão de 1 MiB). Acima dele a resposta é \`413\`.

> **Para NATS Core:** \`partition\` é sempre \`0\` e \`offset\` é \`-1\` (sem persistência). Para NATS JetStream: \`offset\` é o sequence number do stream.

**REST Consume — Request:**

\`\`\`json
POST /events/orders/consume
{
  "group_id": "my-consumer",
  "max_messages": 100,
  "timeout_ms": 5000
}
\`\`\`

Envie um único objeto JSON em UTF-8, de até 64 KiB com os espaços. O Event Gateway recusa o corpo inválido (\`400\`) ou grande demais (\`413\`) antes de buscar mensagens.

\`max_messages\` vai de 1 a \`HTTP_MAX_CONSUME_MESSAGES\` (padrão de 1000). Se você omitir o campo ou enviar zero, o limite da chamada é 100 ou o máximo configurado, o que for menor. \`timeout_ms\` limita a espera a até 30000 ms. Se omitido ou menor ou igual a zero, vale 5000 ms.

**REST Consume — Response:**

\`\`\`json
{
  "data": [
    {
      "key": "user-123",
      "value": { "event": "order.created" },
      "partition": 0,
      "offset": 42,
      "timestamp": "2024-01-15T10:30:00.123Z",
      "headers": { "source": "checkout-service" }
    }
  ]
}
\`\`\`

**SSE Stream — Conectando:**

\`\`\`bash
curl -N -H "Authorization: Bearer <token>" \\
  "https://api.example.com/events/orders/stream?group=my-group&offset=latest"
\`\`\``,
    },
    {
      id: "formato-mensagens",
      title: "Formato das Mensagens e Erros",
      body: `REST Consume, SSE, WebSocket e Webhook entregam cada mensagem com os mesmos campos:

| Campo | Tipo | Descrição |
|-------|------|-----------|
| \`key\` | string | Chave da mensagem (\`""\` sem chave) |
| \`value\` | any | O valor, como JSON; \`null\` para uma mensagem sem valor |
| \`encoding\` | string | \`"base64"\` quando o valor não é JSON: \`value\` é então uma string base64 com os bytes da mensagem. Ausente para valores JSON |
| \`partition\` | number | Partição (0 para NATS) |
| \`offset\` | number | Offset ou sequence do stream (-1 para NATS Core) |
| \`timestamp\` | string | RFC 3339 em UTC, com milissegundos. Kafka: o timestamp do record; JetStream: quando o stream gravou a mensagem; NATS Core: quando o Event Gateway a recebeu |
| \`headers\` | object | Headers da mensagem, quando houver |

O Event Gateway interpreta os bytes como JSON sempre que eles formam um valor JSON válido em UTF-8. Por exemplo, \`42\` chega como número e \`"42"\` como string. No Kafka, um registro sem valor (tombstone) chega como \`null\`. Um valor de zero bytes chega como \`""\` com \`"encoding": "base64"\`.

**Erros HTTP** do Event Gateway seguem o formato abaixo, inclusive durante o handshake WebSocket. Depois que a sessão abre, uma publicação recusada recebe um frame com \`type: "error"\` e \`message\`.

\`\`\`json
{ "error": { "code": "invalid_request", "message": "group_id is required" } }
\`\`\`

| HTTP | \`code\` |
|------|--------|
| 400 | \`invalid_request\` |
| 401 | \`unauthorized\` |
| 403 | \`forbidden\` |
| 404 | \`not_found\` |
| 405 | \`method_not_allowed\` |
| 409 | \`conflict\` |
| 413 | \`payload_too_large\` |
| 422 | \`schema_validation_failed\` |
| 426 | \`upgrade_required\` |
| 500 | \`internal_error\` |
| 501 | \`not_supported\` |
| 502 | \`broker_error\` |
| 503 | \`unavailable\` |`,
    },
    {
      id: "deploy-undeploy",
      title: "Deploy e Undeploy",
      body: `Após criar e configurar uma Event API, você precisa **publicá-la** em cada ambiente em que ela deve ficar acessível:

1. Escolha o ambiente no seletor do console
2. Acesse a página de detalhes da Event API
3. Clique em **Publicar** (ou **Republicar**, para aplicar mudanças de plugins, context path ou protocolos)
4. O sistema cria as rotas de REST Produce, REST Consume, SSE e WebSocket habilitadas naquele ambiente

Cada ambiente tem o seu deployment: rotas, quem publicou e quando. Publicar ou despublicar em um ambiente não muda os outros. Os pontos coloridos ao lado do status mostram em que ambientes a Event API está publicada; ela fica **Active** enquanto estiver publicada em algum.

O campo \`X-Environment-ID\` da API administrativa seleciona um ambiente. Omita o header para usar o padrão. Um valor vazio, inválido, repetido ou um UUID de valor zero resulta em \`400\`. Um UUID válido que não identifica um ambiente resulta em \`404\`.

**Publicação via WebSocket**, as **origens de navegador permitidas** e a validação de schema valem em todos os ambientes após a atualização do Event Gateway. As origens são verificadas ao abrir a sessão. O gateway verifica a permissão e o schema a cada publicação.

Desligar um protocolo bloqueia novas requisições em todos os ambientes. Religá-lo libera as rotas que ainda existem. Para criar uma rota que falta ou mudar o caminho publicado, republique naquele ambiente. O painel **Endpoints** mostra os caminhos da publicação selecionada para os protocolos ainda habilitados.

O **Webhook** lê do broker e dispensa rota pública. Uma Event API só com webhooks continua ativa enquanto houver pelo menos um deployment. Publicá-la em dois ambientes não duplica as assinaturas.

**O que acontece no deploy:**

Cada protocolo de entrada habilitado ganha uma rota no API Gateway.

| Protocolo | Rota no API Gateway |
|-----------|-------------|
| REST Produce | \`POST /events/{slug}/produce → event-gateway:8090/topics/{slug}/produce\` |
| REST Consume | \`POST /events/{slug}/consume → event-gateway:8090/topics/{slug}/consume\` |
| SSE Stream | \`GET /events/{slug}/stream → event-gateway:8090/topics/{slug}/stream\` (timeout 3600s) |
| WebSocket | \`GET /events/{slug}/ws → event-gateway:8090/topics/{slug}/ws\` (enable_websocket: true) |

Cada rota inclui:
- **proxy-rewrite** — reescreve a URI pública para a URI interna do Event Gateway e envia a chave do Event Gateway (\`FUSEONE_EVENT_GATEWAY_KEY\`, lida do ambiente do API Gateway)
- **Plugins configurados** — auth, rate-limit, ou qualquer plugin do API Gateway
- **Labels** — \`_fuseone_event_api: <id>\` para rastreabilidade

**Despublicar:** remove as rotas da Event API no ambiente selecionado. Sem deployment em nenhum ambiente, o status volta para "Draft" e o Event Gateway deixa de atendê-la.

**Promover** solicita a publicação em outro ambiente das configurações das rotas registradas na origem no momento do pedido. O fluxo de **Promoções** exige \`apis:write\` e \`kafka:write\`. O rollback exige uma publicação anterior no destino e que a promoção ainda seja a última publicação lá.

**Slug:** enquanto a Event API estiver publicada em algum ambiente, o slug não muda (as rotas o mapeiam para o tópico). Despublique em todos os ambientes antes de trocá-lo.

**Excluir:** remove as rotas da Event API em todos os ambientes e depois a Event API. Uma conexão usada por Event APIs não é excluída: a resposta 409 lista as Event APIs que a usam.

> **Nenhum plugin custom é necessário.** O API Gateway funciona como proxy reverso normal — a inteligência está no deployer que cria as rotas automaticamente.`,
    },
    {
      id: "plugins-auth",
      title: "Auth e Rate Limiting",
      body: `O campo \`plugins\` define as políticas das rotas da Event API. No console, use o card **Políticas** da página da Event API.

1. Clique em **Adicionar política** e escolha o plugin na galeria
2. Use o formulário ou **Editar JSON**. Plugins sem formulário abrem diretamente em JSON. Clique em **Aplicar**
3. Clique em **Salvar**. Até lá, o card avisa que há mudanças não salvas
4. Clique em **Republicar** em cada ambiente já publicado. O aviso de desatualização aparece quando a configuração salva para as rotas difere da usada na publicação daquele ambiente

Configure as credenciais do consumidor em **Aplicações**. Na Event API, informe um objeto JSON por plugin. O \`key-auth\` aceita \`{}\` para usar os padrões. O \`limit-count\` exige \`count\` e \`time_window\` ou uma lista de regras em \`rules\`.

Pela API de administração, omita \`plugins\` para manter as políticas atuais. Ao enviar \`plugins\`, inclua todas as políticas que deseja manter. Enviar \`"plugins": {}\` remove todas as políticas próprias da Event API.

As rotas reservam \`proxy-rewrite\` para mapear o caminho e enviar a chave do Event Gateway. A galeria também omite \`redirect\`, \`traffic-split\` e \`grpc-transcode\`.

**Exemplo — Key Auth + Rate Limit:**

\`\`\`json
{
  "key-auth": { "hide_credentials": true },
  "limit-count": {
    "key": "consumer_name",
    "count": 1000,
    "time_window": 60,
    "rejected_code": 429
  }
}
\`\`\`

**Exemplo — JWT Auth:**

\`\`\`json
{
  "jwt-auth": {},
  "limit-req": {
    "rate": 100,
    "burst": 50
  }
}
\`\`\`

Esses plugins são injetados em **todas as rotas** da Event API junto com o \`proxy-rewrite\`. O API Gateway aplica auth e rate-limit **antes** de encaminhar para o Event Gateway.

Com \`"key": "consumer_name"\`, cada rota conta as requisições por consumidor. Para compartilhar o contador entre as rotas desta Event API, defina um \`group\` exclusivo para ela no \`limit-count\`.`,
    },
    {
      id: "access-control",
      title: "Controle de acesso",
      body: `Na seção **Access Control** da Event API, cada regra libera um consumidor do API Gateway, pelo username:

| Permissão | Vale para |
|-----------|-----------|
| **Can Produce** | REST produce, publicação via WebSocket e sessões só de publicação (\`?mode=publish\`) |
| **Can Consume** | REST consume |
| **Can Stream** | SSE e leitura via WebSocket |

- **Sem regras**, a Event API aceita toda requisição que o API Gateway deixa passar.
- **Com regras**, só os consumidores listados entram, cada um só no que a regra permite. Uma requisição sem consumidor autenticado é recusada (401), e um consumidor fora da lista também (403).
- O consumidor vem do plugin de autenticação da Event API (por exemplo \`key-auth\`): o API Gateway descarta o header que o cliente manda e envia o consumidor que autenticou.
- Uma mudança de regra vale para a próxima requisição. Ela também encerra um stream SSE ou WebSocket aberto que perdeu a permissão.
- O Event Gateway só aceita requisições que trazem a chave do API Gateway. Mantenha a porta 8090 privada mesmo assim.`,
    },
  ],
}

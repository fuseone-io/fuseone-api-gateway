// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { DocArticle } from "../types"

export const webhookArticle: DocArticle = {
  slug: "webhook-delivery",
  title: "Webhook Delivery",
  description:
    "Envio de mensagens por HTTP POST com registro persistente, retry e assinatura HMAC.",
  icon: "Webhook",
  tags: ["kafka", "nats", "webhook", "delivery", "hmac", "retry", "push", "outbox", "ordering"],
  content: [
    {
      id: "visao-geral-wh",
      title: "Visão Geral",
      body: `O Webhook Delivery Engine do Event Gateway entrega mensagens para URLs externas via **HTTP POST**, com:

- **Registro ao menos uma vez no Kafka e no JetStream** — o gateway grava uma entrega por subscriber ativo cujo filtro aceita a mensagem antes de confirmar o consumo
- **Assinatura HMAC-SHA256** — payload assinado no header \`X-Webhook-Signature-256\`
- **Retry persistente** — tentativas e esperas configuráveis (padrão: 4 tentativas, com 10s, 30s e 90s entre elas), que sobrevivem a um restart
- **Entrega ordenada** — opcional, uma mensagem por vez para cada chave
- **Delivery log** — status, tentativas, último status HTTP e erro de cada entrega
- **Hot reload** — novas subscriptions são ativadas em tempo real via LISTEN/NOTIFY

**Fluxo:**

\`\`\`
Kafka topic / NATS subject → Event Gateway (consumer dedicado)
    ↓
Para cada mensagem: grava uma entrega por subscriber ativo (filtro aplicado)
    ↓ depois confirma a mensagem no consumer
Senders (em todas as réplicas) pegam as entregas devidas:
    → POST https://cliente.com/webhook
      Content-Type: application/json
      X-Webhook-Signature-256: sha256=<hex>
      X-Delivery-ID: <uuid>
      X-Event-API-ID: <uuid>
    ↓
    Sucesso (2xx): entrega concluída
    Falha: nova tentativa após a espera → falha definitiva após esgotar as tentativas
\`\`\`

Se o banco estiver indisponível, o consumer tenta gravar de novo. No Kafka e no JetStream, se o consumer parar antes da confirmação, outro pode receber a mensagem. O NATS Core não reentrega mensagens perdidas antes da gravação.

**Diferença dos outros protocolos:**

| Protocolo | Modelo | Quem inicia |
|-----------|--------|-------------|
| REST | Request/Response | Cliente |
| SSE | Streaming unidirecional | Cliente |
| WebSocket | Bidirecional | Cliente |
| **Webhook** | **Push** | **Servidor** |`,
    },
    {
      id: "configuracao-wh",
      title: "Configuração",
      body: `Para configurar webhooks em uma Event API:

1. Acesse a página de detalhes da Event API
2. Habilite o toggle **Webhook** nos protocolos
3. Na seção **Webhook Subscriptions**, clique em **Adicionar Webhook**
4. Preencha:

| Campo | Obrigatório | Descrição |
|-------|-------------|-----------|
| **URL** | Sim | Endpoint que receberá o POST |
| **Secret** | Não | Chave para assinatura HMAC-SHA256 |
| **Descrição** | Não | Identificador da subscription |
| **Headers** | Não | Enviados em cada entrega (por exemplo \`Authorization\`); até 32 |
| **Tentativas / Esperas** | Não | A retry policy, abaixo |
| **Entrega ordenada** | Não | Uma mensagem por vez para cada chave |
| **Ativo** | Sim | Toggle para habilitar/desabilitar |

Uma Event API pode ter vários webhooks. O gateway consulta os subscribers ativos quando consome a mensagem. Um subscriber inativo fica fora dessa seleção. Se a desativação ocorrer depois da gravação, o sender que encontrar o subscriber inativo marca a entrega como \`skipped\` (\`subscription_inactive\`).

**Headers:** o gateway define \`Content-Type\`, \`User-Agent\`, \`X-Delivery-ID\`, \`X-Event-API-ID\` e \`X-Webhook-Signature-256\`, e o HTTP define \`Host\`, \`Content-Length\` e os headers de conexão: esses nomes são recusados. Valores com quebra de linha ou caracteres de controle também. Cada valor é um texto, e cada nome aparece uma vez só, sem distinção de maiúsculas.

**Retry Policy (padrão):**
\`\`\`json
{
  "max_attempts": 4,
  "backoff_seconds": [10, 30, 90]
}
\`\`\`

\`max_attempts\` conta todas as tentativas, inclusive a primeira (de 1 a 20). \`backoff_seconds[i]\` é a espera depois da tentativa i+1, e a última se repete (de 1 a 20 esperas, cada uma de 1 a 86400 segundos). Subscriptions criadas antes desta versão mantêm a política que tinham.`,
    },
    {
      id: "entrega-wh",
      title: "Entrega e Retries",
      body: `Cada entrega fica no banco com o body a enviar. O sender reserva uma entrega por 2 minutos. Se a réplica parar durante o envio, outra pode retomar a entrega depois desse prazo. O circuito aberto ou a desativação do webhook podem impedir até o primeiro POST.

Use o \`X-Delivery-ID\` para descartar repetições da mesma entrega. Se o broker reenviar uma mensagem gravada antes da confirmação, o gateway pode criar outra entrega com outro ID. Use um identificador estável do evento para reconhecer essas repetições.

**Status no delivery log:**

| Status | Significado |
|--------|-------------|
| \`pending\` | Aguardando a primeira tentativa ou a próxima |
| \`success\` | Entregue (2xx); o body é descartado |
| \`failed\` | Tentativas esgotadas; o último status HTTP e o erro ficam registrados |
| \`skipped\` | Não enviada: webhook inativo (\`subscription_inactive\`) ou circuito aberto (\`circuit_open\`) |

**Retry manual:** uma entrega \`failed\` ou \`skipped\` pode ser reenviada pelo delivery log, com as tentativas da política de novo. Entregas de antes desta versão não guardaram a mensagem e aparecem como \`no_payload\`: não podem ser reenviadas.

**Circuit breaker:** cada entrega que falha de vez conta uma falha consecutiva; no limite configurado, o circuito abre e as entregas seguintes são puladas (\`skipped\`). Depois de 5 minutos, uma entrega passa como teste: se der certo o circuito fecha, se falhar ele abre de novo por mais 5 minutos.

Com **entrega ordenada**, uma entrega espera até a anterior com a mesma chave terminar, inclusive nos retries automáticos. Um retry manual espera a entrega em andamento e mantém a posição original entre as demais pendências da chave. Mensagens sem chave seguem uma única fila por webhook. Sem a opção, as entregas seguem em paralelo.

**Retenção:** entregas concluídas ficam no delivery log por 7 dias (\`WEBHOOK_DELIVERY_RETENTION_DAYS\`, de 1 a 365). Entregas pendentes ficam até terminar.`,
    },
    {
      id: "assinatura-hmac",
      title: "Assinatura HMAC",
      body: `Se um webhook tem \`secret\` configurado, cada request inclui o header \`X-Webhook-Signature-256\` com a assinatura HMAC-SHA256 do body.

O secret é write-only: a API e o console nunca o mostram de volta (\`secret_set\` diz se há um), e deixar o campo vazio ao editar mantém o atual. Com \`GATEWAY_CONFIG_KEY\` definida, ele é armazenado selado.

Se o Event Gateway conseguir ler do broker, mas não conseguir abrir o secret, ele registra as entregas que passam pelo filtro. Elas ficam pendentes, sem envio HTTP, até que o sender consiga abrir o secret.

**Formato:** \`sha256=<hex-encoded-hmac>\`

**Verificação (Node.js):**

Assine os bytes recebidos, antes de qualquer parse do JSON:

\`\`\`javascript
const crypto = require("crypto");

function verifySignature(body, secret, signature) {
  const expected = Buffer.from("sha256=" + crypto
    .createHmac("sha256", secret)
    .update(body)
    .digest("hex"));
  const got = Buffer.from(signature || "");
  return got.length === expected.length && crypto.timingSafeEqual(expected, got);
}

app.post("/webhook", express.raw({ type: "application/json" }), (req, res) => {
  const sig = req.headers["x-webhook-signature-256"];
  if (!verifySignature(req.body, SECRET, sig)) {
    return res.status(401).send("Invalid signature");
  }
  res.status(200).send("OK");
});
\`\`\`

**Verificação (Python):**

\`\`\`python
import hmac, hashlib

def verify_signature(body: bytes, secret: str, signature: str) -> bool:
    expected = "sha256=" + hmac.new(
        secret.encode(), body, hashlib.sha256
    ).hexdigest()
    return hmac.compare_digest(expected, signature)
\`\`\`

**Headers incluídos em cada request:**

| Header | Descrição |
|--------|-----------|
| \`Content-Type\` | \`application/json\` |
| \`X-Webhook-Signature-256\` | Assinatura HMAC-SHA256 (se secret configurado) |
| \`X-Delivery-ID\` | UUID único da entrega |
| \`X-Event-API-ID\` | UUID da Event API |
| \`User-Agent\` | \`FuseOne-Event-Gateway/1.0\` |`,
    },
    {
      id: "payload-wh",
      title: "Payload",
      body: `O body do POST contém a mensagem em formato JSON:

\`\`\`json
{
  "key": "user-123",
  "value": { "event": "order.created", "data": { "amount": 99.90 } },
  "partition": 0,
  "offset": 42,
  "timestamp": "2024-01-15T10:30:00.123Z",
  "headers": { "source": "checkout-service" },
  "topic": "prod.events.orders.v2",
  "slug": "orders"
}
\`\`\`

| Campo | Tipo | Descrição |
|-------|------|-----------|
| \`key\` | string | Chave da mensagem |
| \`value\` | any | Valor da mensagem (JSON); \`null\` para um registro sem valor (tombstone do Kafka); string base64 quando o valor não é JSON, \`""\` para zero bytes |
| \`encoding\` | string | \`"base64"\` quando o valor não é JSON; ausente nos demais casos |
| \`partition\` | number | Partição (0 para NATS) |
| \`offset\` | number | Offset/sequence (-1 para NATS Core) |
| \`timestamp\` | string | RFC 3339 em UTC, com milissegundos |
| \`headers\` | object | Headers da mensagem |
| \`topic\` | string | Nome do tópico/subject |
| \`slug\` | string | Slug da Event API |

Um valor que não é JSON chega em base64, com \`"encoding": "base64"\`.

> **Resposta esperada:** O receiver deve retornar status **2xx** para confirmar o recebimento. Qualquer outro status ou timeout (30s) é tratado como falha e dispara retry. Redirecionamentos (3xx) não são seguidos e contam como falha: cadastre a URL final.`,
    },
  ],
}

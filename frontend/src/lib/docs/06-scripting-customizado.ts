// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { DocCategory } from "./types"

export const scriptingCategory: DocCategory = {
  slug: "scripting-customizado",
  title: "Scripting Customizado",
  description:
    "Estenda o API Gateway com scripts JavaScript (plugin script) para a lógica que os plugins declarativos não cobrem.",
  icon: "Code",
  articles: [
    // ── 1. O plugin script ──────────────────────────────────────
    {
      slug: "introducao-script",
      title: "Scripts JavaScript no Gateway",
      description:
        "Entenda o plugin script: o que ele faz, quando usá-lo, as fases em que roda e como configurá-lo.",
      icon: "Terminal",
      tags: ["javascript", "script", "scripting"],
      content: [
        {
          id: "o-que-e-o-plugin-script",
          title: "O que é o Plugin script",
          body: `O plugin \`script\` executa JavaScript escrito por você dentro do API Gateway, em um motor QuickJS-ng embutido. Ele existe para a lógica que nenhuma configuração de plugin consegue expressar.

Com um script você pode:

- **Ler qualquer variável do gateway** (método, path, headers, cookies, query, IP do cliente, consumer, variáveis \`ctx_*\`)
- **Alterar a requisição** enviada ao upstream: headers e path
- **Responder no lugar do upstream** (bloquear, validar, devolver uma resposta pronta)
- **Alterar a resposta**: status e headers, ou substituí-la por completo
- **Reescrever o body** da resposta (por exemplo, remover campos internos de um JSON)
- **Definir variáveis** \`ctx_*\` disponíveis após o fim da função para as etapas seguintes. A rota já foi selecionada
- **Registrar uma linha de log** só para as requisições que importam

O script roda isolado: não tem rede, arquivos, timers nem módulos, e cada chamada tem limite de tempo e de memória.

### Quando preferir um plugin declarativo

Se um plugin resolve o problema com configuração, use o plugin. Ele é mais simples de revisar, não tem custo de execução de JavaScript e não quebra por um erro de código. Alguns exemplos:

| Necessidade | Plugin |
|-------------|--------|
| Reescrever path, host ou headers da requisição | \`proxy-rewrite\` |
| Alterar status, headers ou body da resposta de forma fixa | \`response-rewrite\` |
| Consultar um serviço externo antes de encaminhar | \`http-callout\` |
| Validar headers e body com JSON Schema | \`request-validation\` |
| Mascarar dados pessoais na resposta | \`data-masking\` |
| Devolver respostas simuladas | \`mocking\` |
| Restringir acesso por consumer | \`consumer-restriction\` |

Use o \`script\` para o que sobra: regras que combinam vários headers, claims e variáveis, transformações condicionais de JSON, ou variáveis derivadas de outras.

> **Nota:** Scripts Lua e funções serverless do gateway anterior não são suportados. Para migrar, reescreva a lógica como um plugin \`script\` em JavaScript, usando a API \`r\` descrita nesta documentação. Veja **Migrar de serverless-* (Lua)** em Boas Práticas e Limitações.`,
        },
        {
          id: "fases",
          title: "Fases de Execução",
          body: `O script declara, como funções globais, as fases em que quer rodar. Só as fases declaradas são executadas, e o script precisa declarar pelo menos uma delas; caso contrário a configuração é recusada.

| Função | Quando roda | O que pode fazer |
|--------|-------------|------------------|
| \`request(r)\` | Antes de encaminhar ao upstream | Alterar headers e path da requisição, definir variáveis, responder no lugar do upstream (\`r.respond\`) |
| \`response(r)\` | Quando o upstream (ou um plugin) respondeu, antes da resposta sair | Alterar status e headers da resposta, definir variáveis, substituir a resposta (\`r.respond\`) |
| \`body(r, text)\` | Com o body da resposta, decodificado | Devolver o novo body (string) ou nada para mantê-lo; definir variáveis |
| \`log(r)\` | Depois que a resposta foi enviada | Ler variáveis e escrever logs com \`r.log\` |

\`\`\`javascript
function request(r) {
  // antes do upstream
}

function response(r) {
  // status e headers da resposta
}

function body(r, text) {
  // body da resposta; devolva a nova string ou nada
}

function log(r) {
  // depois que a resposta saiu
}
\`\`\`

### Detalhes de cada fase

- **Ordem com outros plugins:** o \`script\` roda depois do \`http-callout\` na fase de requisição, então as variáveis que o callout definiu já estão disponíveis.
- **Resposta própria:** quando \`request(r)\` chama \`r.respond\`, as fases \`response\` e \`body\` do mesmo script não rodam para essa requisição.
- **Fase body:** recebe o body como texto, com no máximo \`max_body_size\` bytes. Uma resposta comprimida é decodificada antes; se a codificação não puder ser decodificada, a fase é pulada e um aviso vai para o log. Como o body pode mudar, as respostas de uma rota com \`body\` declarado saem sem \`Content-Length\`, \`Content-Encoding\`, \`Content-Range\`, \`ETag\` e \`Last-Modified\`.
- **Status e headers já enviados:** na fase \`body\`, status e headers já saíram. Nela só o body e as variáveis (\`r.setVar\`) mudam; para mudar status ou headers, use \`response(r)\`.
- **Fase log:** roda depois da resposta. Alterações pedidas nela (headers, variáveis, \`respond\`) não têm efeito; use-a para \`r.log\`.

> **Dica:** Declare \`body\` só quando precisar dele. A rota passa a guardar o body da resposta em memória e a enviá-lo sem compressão nem \`Content-Length\`.`,
        },
        {
          id: "configuracao",
          title: "Configuração",
          body: `| Campo | Tipo | Padrão | Limites | Descrição |
|-------|------|--------|---------|-----------|
| \`source\` | string | — (obrigatório) | — | Código JavaScript com as funções de fase |
| \`timeout_ms\` | inteiro | \`10\` | 1 a 1000 | Tempo máximo de cada chamada de fase, em milissegundos |
| \`memory_limit_mb\` | inteiro | \`16\` | 1 a 256 | Memória do motor do script, em MiB |
| \`max_body_size\` | inteiro | \`1048576\` (1 MiB) | 1 a 10485760 (10 MiB) | Bytes do body que a fase \`body\` recebe; também o limite do body da requisição com \`read_request_body\` |
| \`read_request_body\` | boolean | \`false\` | — | Lê o body da requisição para \`r.body\` na fase \`request\` |
| \`on_error\` | \`fail\` ou \`continue\` | \`fail\` | — | O que fazer quando o script lança erro, estoura o tempo ou a memória |

Com \`on_error: "fail"\`, erros em \`request\` ou \`response\` geram **500** com a mensagem \`script failed\`. Em \`body\`, só o corpo é substituído e o status já enviado permanece. Em \`log\` a resposta já saiu. Use \`"continue"\` apenas quando a falha puder ser ignorada.

O código é carregado e validado quando a configuração é aplicada: um erro de sintaxe, uma exceção no código de nível superior, um código de nível superior que não termina em 1 segundo ou um script sem nenhuma função de fase fazem a configuração ser recusada.

### Exemplo de configuração

\`\`\`json
{
  "plugins": {
    "script": {
      "source": "function request(r) {\\n  r.setHeader(\\"X-Route\\", r.routeId);\\n}",
      "timeout_ms": 10,
      "memory_limit_mb": 16,
      "on_error": "fail"
    }
  }
}
\`\`\`

No console, escolha o plugin \`script\`. O editor tem destaque de sintaxe JavaScript e autocomplete dos membros de \`r\`. Os botões **Request**, **Response**, **Body** e **Log** acrescentam a função da fase, e ficam marcados quando o código já a declara. A **Library** traz exemplos prontos em JavaScript: headers, segurança, transformação de JSON, logs e roteamento. Abaixo do código ficam **On Error** e o grupo **Limits**.

Uma fase declarada com \`const\` ou \`let\` não fica no escopo global e nunca é chamada. O editor avisa quando isso acontece. Use \`function request(r) { ... }\`.`,
        },
      ],
    },

    // ── 2. API r e exemplos ─────────────────────────────────────
    {
      slug: "api-e-exemplos",
      title: "A API r e Exemplos",
      description:
        "Referência dos métodos do objeto r e exemplos prontos: headers, bloqueio, reescrita de body e variáveis do http-callout.",
      icon: "Library",
      tags: ["javascript", "script", "api", "exemplos"],
      content: [
        {
          id: "api-r",
          title: "A API r",
          body: `Cada função de fase recebe \`r\`, uma visão da requisição. Toda leitura devolve uma **string**, ou \`undefined\` quando o valor não existe. As alterações pedidas são aplicadas quando a função retorna, não no momento da chamada.

### Leitura

| Membro | Descrição |
|--------|-----------|
| \`r.var(nome)\` | Qualquer variável do gateway, por exemplo \`r.var("remote_addr")\`, \`r.var("request_uri")\`, \`r.var("ctx_tier")\` |
| \`r.method\` | Método HTTP (\`request_method\`) |
| \`r.path\` | Path sem a query (\`uri\`) |
| \`r.query\` | Query string, sem o \`?\` (\`args\`) |
| \`r.host\` | Host da requisição |
| \`r.clientIp\` | IP do cliente (\`remote_addr\`) |
| \`r.routeId\` | ID da rota |
| \`r.serviceId\` | ID do serviço, quando houver |
| \`r.consumer\` | Nome do consumer autenticado, quando houver |
| \`r.status\` | Status da resposta, como número (fases \`response\`, \`body\` e \`log\`) |
| \`r.body\` | Body da requisição, na fase \`request\`, com \`read_request_body: true\` |
| \`r.arg(nome)\` | Parâmetro da query (\`arg_<nome>\`) |
| \`r.cookie(nome)\` | Cookie (\`cookie_<nome>\`) |
| \`r.header(nome)\` | Header da requisição; o nome não diferencia maiúsculas e minúsculas |
| \`r.responseHeader(nome)\` | Header da resposta (fases \`response\` e \`body\`) |
| \`r.phase\` | Nome da fase em execução |

Variáveis \`ctx_<nome>\` são as definidas pelo \`http-callout\` (campo \`variables\`) ou por \`r.setVar\`.

### Alteração

| Método | Fases | Efeito |
|--------|-------|--------|
| \`r.setHeader(nome, valor)\` | \`request\`, \`response\` | Define um header da requisição enviada ao upstream (em \`request\`) ou da resposta (em \`response\`) |
| \`r.removeHeader(nome)\` | \`request\`, \`response\` | Remove o header |
| \`r.setVar(nome, valor)\` | \`request\`, \`response\`, \`body\` | Define \`ctx_<nome>\` para as etapas seguintes. O valor só muda após o retorno da função |
| \`r.setPath(path)\` | \`request\` | Troca o path enviado ao upstream; a query original é mantida, a não ser que o novo path traga a sua |
| \`r.setStatus(status)\` | \`response\` | Troca o status da resposta |

Chamar \`setPath\` fora de \`request\` ou \`setStatus\` fora de \`response\` não tem efeito e gera um aviso no log. Status fora do intervalo 100 a 599 são ignorados.

### Resposta própria

\`r.respond(status, body, headers)\`:

- **Em \`request\`:** responde no lugar do upstream, que não é chamado.
- **Em \`response\`:** substitui a resposta do upstream (status, headers e body).
- Se \`body\` é uma string, é enviado como está. Se é um objeto, é serializado como JSON e o header \`Content-Type: application/json\` é adicionado.
- \`headers\` é um objeto opcional, por exemplo \`{ "Retry-After": "60" }\`.

### Log

\`r.log(...args)\` junta os argumentos com espaço e escreve uma linha de log no nível info, com o ID da rota.`,
        },
        {
          id: "exemplos-headers",
          title: "Exemplo: Headers, Variáveis e Path",
          body: `Lê partes da requisição, ajusta headers, define uma variável e versiona o path:

\`\`\`javascript
function request(r) {
  // header derivado de outras partes da requisição
  r.setHeader("X-Route", r.routeId);

  // header interno que não deve chegar ao upstream
  r.removeHeader("X-Debug");

  // variável lida por outros plugins como ctx_tier
  r.setVar("tier", r.header("x-tenant") === "acme" ? "gold" : "free");

  // /orders?id=7 vai ao upstream como /v2/orders?id=7
  r.setPath("/v2" + r.path);
}
\`\`\`

Na fase de resposta, os mesmos métodos agem sobre a resposta:

\`\`\`javascript
function response(r) {
  // não expor um header interno do upstream
  r.removeHeader("X-Internal-Order");

  if (r.var("ctx_tier") === "gold") r.setHeader("X-Tier", "gold");
}
\`\`\``,
        },
        {
          id: "exemplos-bloqueio",
          title: "Exemplo: Bloquear ou Responder Antes do Upstream",
          body: `\`r.respond\` encerra a requisição com a resposta do script. Use \`return\` para deixar claro que nada mais roda depois:

\`\`\`javascript
function request(r) {
  // sem tenant: 400 com body JSON
  if (!r.header("x-tenant")) {
    return r.respond(400, { message: "tenant required" });
  }

  // tenant desativado: 410 com texto e header
  if (r.header("x-tenant") === "old") {
    return r.respond(410, "gone", { "Retry-After": "60" });
  }
  // os demais seguem para o upstream
}
\`\`\`

O primeiro caso responde \`{"message":"tenant required"}\` com \`Content-Type: application/json\`. O segundo responde o texto \`gone\` com o header \`Retry-After\`.

### Validar o body da requisição

Com \`read_request_body: true\`, o body da requisição fica em \`r.body\`:

\`\`\`javascript
// configuração: { "read_request_body": true }
function request(r) {
  const doc = JSON.parse(r.body ?? "{}");
  if (!(doc.amount > 0)) {
    return r.respond(422, { message: "amount must be positive" });
  }
  r.setHeader("X-Amount", String(doc.amount));
}
\`\`\`

### Substituir a resposta do upstream

\`\`\`javascript
function response(r) {
  if (r.responseHeader("x-order") === "o-7") {
    r.respond(451, { message: "blocked" });
  }
}
\`\`\``,
        },
        {
          id: "exemplos-body",
          title: "Exemplo: Reescrever o Body da Resposta",
          body: `A fase \`body\` recebe o body como texto (já decodificado se vier comprimido) e devolve o novo body. Este exemplo remove um campo interno e acrescenta o status:

\`\`\`javascript
function body(r, text) {
  const doc = JSON.parse(text);
  delete doc.secret;
  doc.status = r.status;
  return JSON.stringify(doc);
}
\`\`\`

Para \`{"id": 1, "secret": "s3"}\` com status 200, o cliente recebe \`{"id":1,"status":200}\`.

Se a função não devolver nada (\`undefined\` ou \`null\`), o body original é mantido. Isso permite reescrever só algumas respostas:

\`\`\`javascript
function body(r, text) {
  if (r.status !== 200) return; // erros passam como estão
  if (!(r.responseHeader("content-type") ?? "").includes("json")) return;
  const doc = JSON.parse(text);
  delete doc.internal;
  return JSON.stringify(doc);
}
\`\`\`

> **Atenção:** \`JSON.parse\` lança erro se o texto não for JSON. Com \`on_error: "fail"\`, isso troca o body por \`script failed\`. Verifique o tipo do conteúdo antes, ou use \`try/catch\`.`,
        },
        {
          id: "exemplos-http-callout",
          title: "Exemplo: Usar Variáveis do http-callout",
          body: `O \`http-callout\` consulta um serviço externo e copia campos da resposta JSON para variáveis \`ctx_<nome>\`. Como o \`script\` roda depois dele, o script pode decidir com base nessas variáveis, sem fazer chamadas de rede.

Configuração do \`http-callout\` na rota:

\`\`\`json
{
  "http-callout": {
    "uri": "https://risk.internal.example.com/decision",
    "exit_on_error": true,
    "ignore_timeouts": false,
    "variables": [
      { "name": "risk_score", "source": "$.score" }
    ]
  }
}
\`\`\`

Script na mesma rota:

\`\`\`javascript
function request(r) {
  const raw = r.var("ctx_risk_score");
  const score = Number(raw);
  if (typeof raw !== "string" || !raw.trim() || !Number.isFinite(score) || score < 0 || score > 1) {
    return r.respond(503, { message: "risk score unavailable" });
  }
  if (score > 0.9) {
    return r.respond(403, { message: "blocked" });
  }
  r.setHeader("X-Risk-Score", String(score));
}
\`\`\`

O script espera uma pontuação entre 0 e 1, recebida como texto. Um valor ausente, vazio, não numérico ou fora desse intervalo interrompe a chamada com 503. Uma pontuação acima de 0,9 resulta em 403. Deixe \`on_error\` em \`"fail"\` para que uma falha do script também interrompa a chamada.

### Log seletivo

\`\`\`javascript
function log(r) {
  if (r.status >= 500) r.log("upstream error", r.status, r.path);
}
\`\`\``,
        },
      ],
    },

    // ── 3. Boas práticas e limitações ───────────────────────────
    {
      slug: "boas-praticas-scripting",
      title: "Boas Práticas e Limitações",
      description:
        "Limites do ambiente de execução, tempo e memória, estado entre requisições, depuração e segurança dos scripts.",
      icon: "Shield",
      tags: ["javascript", "script", "limites", "debugging"],
      content: [
        {
          id: "migracao-lua",
          title: "Migrar de serverless-* (Lua)",
          body: `O API Gateway não executa Lua. Uma rota com \`serverless-pre-function\` ou \`serverless-post-function\` responde 503, e uma API cujos flows habilitam um deles não pode ser publicada. No console, essas políticas abrem só para leitura: o código Lua aparece ao lado da tabela de equivalências abaixo.

### Passos

1. Abra a política \`serverless-*\` e copie a lógica.
2. Adicione uma política \`script\` ao mesmo flow e reescreva a função em JavaScript.
3. Remova a política \`serverless-*\` e publique a API.

### Fases

| Lua (\`phase\`) | script |
|--------|--------|
| \`rewrite\`, \`access\`, \`before_proxy\` | \`function request(r)\` |
| \`header_filter\` | \`function response(r)\` |
| \`body_filter\` | \`function body(r, text)\`, que recebe o body inteiro e devolve o body a enviar |
| \`log\` | \`function log(r)\` |

Um mesmo script pode declarar várias fases. Não há \`conf\` nem \`ctx\`: tudo passa por \`r\`.

### Chamadas

| Lua | script |
|-----|--------|
| \`ngx.req.get_headers()[nome]\` | \`r.header(nome)\` |
| \`ngx.req.set_header(nome, valor)\` | \`r.setHeader(nome, valor)\` em \`request\` |
| \`ngx.header[nome] = valor\` | \`r.setHeader(nome, valor)\` em \`response\` |
| \`ngx.var.remote_addr\`, \`ngx.var.<nome>\` | \`r.clientIp\`, \`r.var("<nome>")\` |
| \`ngx.req.get_method()\`, \`ngx.var.uri\` | \`r.method\`, \`r.path\` |
| \`ngx.req.get_uri_args()[nome]\` | \`r.arg(nome)\` |
| \`ngx.req.read_body()\` e \`ngx.req.get_body_data()\` | \`r.body\`, com **Read Request Body** ligado |
| \`ngx.status = s; ngx.say(body); ngx.exit(s)\` | \`return r.respond(s, body, headers)\` |
| \`ngx.req.set_uri(path)\` | \`r.setPath(path)\` |
| \`ngx.log(nivel, ...)\` | \`r.log(...)\` |
| \`ctx.var.<nome> = valor\` | \`r.setVar(nome, valor)\`, lido depois como \`ctx_<nome>\` |
| \`require("cjson")\` | \`JSON.parse\` e \`JSON.stringify\` |

O plugin \`script\` só reescreve o corpo da resposta. Se a função usava \`ngx.req.set_body_data\`, mova a transformação da requisição para o serviço de destino. Para uma chamada HTTP externa como a de \`resty.http\`, configure o plugin \`http-callout\`.

### Exemplo

\`\`\`lua
return function(conf, ctx)
  local key = ngx.req.get_headers()["X-API-Key"]
  if not key or key == "" then
    ngx.status = 401
    ngx.say('{"error": "Missing X-API-Key header"}')
    return ngx.exit(401)
  end
end
\`\`\`

\`\`\`javascript
function request(r) {
  const key = r.header("X-API-Key")
  if (key === undefined || key === "") {
    return r.respond(401, { error: "Missing X-API-Key header" })
  }
}
\`\`\``,
        },
        {
          id: "ambiente-isolado",
          title: "Ambiente Isolado",
          body: `O script não tem acesso a nada fora da requisição. Não existem:

- **Rede:** sem \`fetch\` nem \`XMLHttpRequest\`
- **Arquivos e processo:** sem \`process\`, \`std\` ou \`os\`
- **Timers:** sem \`setTimeout\`
- **Módulos:** sem \`import\` nem \`require\`

O código roda em modo estrito (\`"use strict"\`). A linguagem padrão (objetos, \`JSON\`, \`Math\`, \`Date\`, expressões regulares, \`Array\`, \`Map\` etc.) está disponível.

Para buscar dados de um serviço externo, use o \`http-callout\` antes do script e leia as variáveis que ele define (veja o exemplo na seção anterior).`,
        },
        {
          id: "limites-tempo-memoria",
          title: "Limites de Tempo e Memória",
          body: `Cada chamada de fase tem um limite de tempo (\`timeout_ms\`, padrão 10 ms, máximo 1000 ms). O motor do script tem um limite de memória (\`memory_limit_mb\`, padrão 16 MiB, máximo 256 MiB) e de pilha. O código de nível superior, que roda quando o motor é carregado, tem 1 segundo.

Quando um limite é ultrapassado:

1. A chamada é interrompida.
2. Com \`on_error: "fail"\`, a requisição responde 500; com \`"continue"\`, segue sem o script.
3. O motor que estourou tempo ou memória é descartado, e a próxima requisição recebe um motor novo, com o código carregado de novo.

Um erro comum (uma exceção lançada pelo script) não descarta o motor.

### Recomendações

- Mantenha o padrão de 10 ms sempre que possível. Scripts rodam no caminho de toda requisição da rota.
- Evite laços sobre dados de tamanho desconhecido. Um laço infinito é interrompido pelo timeout, mas custa o tempo inteiro e uma resposta 500.
- Aumente \`max_body_size\` só nas rotas cujas respostas precisam da fase \`body\`. O body inteiro fica em memória.
- Aumente \`memory_limit_mb\` só se o script trabalha com bodies grandes; cada motor pode crescer até esse limite.`,
        },
        {
          id: "estado-entre-requisicoes",
          title: "Estado entre Requisições",
          body: `Um motor é criado por thread de trabalho do gateway e por script configurado, na primeira requisição que o usa, e mantido para as seguintes. Por isso, variáveis de nível superior sobrevivem entre requisições **daquela thread**:

\`\`\`javascript
let n = 0; // vive no motor desta thread

function request(r) {
  n++;
  r.setHeader("X-N", String(n));
}
\`\`\`

Esse estado:

- **Não é compartilhado** entre threads: cada uma tem seu próprio contador.
- **Não sobrevive a mudanças de configuração** nem a reinícios: um script alterado ganha motores novos.
- **É perdido** quando o motor é descartado por tempo ou memória.

Use estado de nível superior apenas para cache de valores calculados a partir do próprio código (por exemplo, uma expressão regular compilada ou uma tabela fixa). Para contadores e limites, use os plugins de rate limiting.

\`\`\`javascript
// bom: constantes compiladas uma vez por motor
const TENANT = /^[a-z0-9-]{3,32}$/;
const BLOCKED = new Set(["old", "test"]);

function request(r) {
  const t = r.header("x-tenant") ?? "";
  if (!TENANT.test(t) || BLOCKED.has(t)) {
    return r.respond(400, { message: "invalid tenant" });
  }
}
\`\`\``,
        },
        {
          id: "debugging",
          title: "Debugging e Troubleshooting",
          body: `### Erros de carga

Erros de sintaxe, exceções no código de nível superior e scripts sem função de fase fazem a configuração do plugin ser recusada, com a mensagem do motor. Corrija o código e aplique de novo.

### Erros em tempo de execução

O log do gateway registra o erro na categoria \`fuseone_gw::script\` com o ID da rota, a fase e o tipo de falha (\`error\`, \`timeout\` ou \`memory\`). A mensagem detalhada e a pilha, quando disponível, ficam no log. Evite lançar erros que incluam segredos.

O código roda com as linhas do seu \`source\`, então os números de linha da pilha correspondem ao que você escreveu.

### Logs do próprio script

\`r.log\` escreve no nível info, com o mesmo alvo \`fuseone_gw::script\` e o ID da rota:

\`\`\`javascript
function request(r) {
  r.log("tenant", r.header("x-tenant"), "path", r.path);
}
\`\`\`

Remova esses logs depois de depurar; eles rodam em toda requisição.

### Métricas

O gateway expõe duas métricas Prometheus por script:

| Métrica | Labels | Descrição |
|---------|--------|-----------|
| \`fuseone_gw_script_total\` | \`route\`, \`phase\`, \`outcome\` | Chamadas por resultado: \`ok\`, \`responded\`, \`error\`, \`timeout\` ou \`memory\` |
| \`fuseone_gw_script_duration_seconds\` | \`route\`, \`phase\` | Duração das chamadas |

Um aumento de \`timeout\` indica que \`timeout_ms\` está curto ou que o script tem um laço caro. \`memory\` indica bodies grandes ou estruturas que crescem sem limite.

### Problemas comuns

| Sintoma | Causa provável |
|---------|----------------|
| Header definido em \`body\` não aparece | Headers já foram enviados; use \`response(r)\` |
| \`r.body\` é \`undefined\` | Falta \`read_request_body: true\` |
| \`r.var("ctx_x")\` é \`undefined\` | O \`http-callout\` não recebeu o campo, ou a variável foi definida em fase posterior |
| Comparação numérica falha | Variáveis são strings; converta com \`Number()\` |
| Contador volta a 1 | Motor diferente (outra thread, configuração nova ou motor descartado) |
| Body não foi reescrito | Codificação de conteúdo que não pôde ser decodificada (veja o aviso no log) |`,
        },
        {
          id: "seguranca-scripts",
          title: "Segurança dos Scripts",
          body: `Mesmo isolado, um script decide o que passa e o que o cliente vê.

**1. Falhe fechado em verificações.** Mantenha \`on_error: "fail"\` em scripts que bloqueiam acesso: um script quebrado recusa a requisição em vez de deixá-la passar. Use \`"continue"\` só em scripts opcionais, como enriquecimento de headers ou logs.

**2. Não logue dados sensíveis.**

\`\`\`javascript
function request(r) {
  // NÃO FAÇA ISSO
  // r.log("token", r.header("authorization"));

  r.log("consumer", r.consumer ?? "anonymous");
}
\`\`\`

**3. Não repasse dados internos ao cliente.** Mensagens de \`r.respond\` devem ser genéricas. Use a fase \`body\` para remover campos internos de respostas JSON.

**4. Valide entradas.** Headers, query e body vêm do cliente. Valide formato e tamanho antes de usá-los em headers, paths ou decisões de acesso.

> **Atenção:** Trate todo script como código de produção: revisão por outra pessoa, testes em um ambiente de desenvolvimento antes da produção e permissão de edição restrita.

### Checklist

- O script poderia ser substituído por um plugin declarativo?
- Declara só as fases que usa (em especial \`body\`)?
- Valida as entradas do cliente?
- Evita logar tokens, senhas e dados pessoais?
- Usa \`on_error: "fail"\` se for uma verificação de acesso?
- Roda bem abaixo de \`timeout_ms\` nas métricas de duração?`,
        },
      ],
    },
  ],
}

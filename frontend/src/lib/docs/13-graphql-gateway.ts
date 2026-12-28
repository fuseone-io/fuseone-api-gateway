// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { DocCategory } from "./types"

export const graphqlGatewayCategory: DocCategory = {
  slug: "graphql-gateway",
  title: "GraphQL Gateway",
  description:
    "Proteja e controle APIs GraphQL com plugins de segurança e limites de complexidade.",
  icon: "Braces",
  articles: [
    // ── 1. Visão Geral ──────────────────────────────────────────────────
    {
      slug: "visao-geral-graphql",
      title: "Visão Geral do GraphQL Gateway",
      description:
        "Publique um endpoint HTTP para GraphQL e conheça os limites dos filtros por operação.",
      icon: "Braces",
      tags: ["graphql", "overview", "gateway", "segurança"],
      content: [
        {
          id: "o-que-e",
          title: "O que é o GraphQL Gateway",
          body: `O gateway pode encaminhar chamadas HTTP ao seu servidor GraphQL e aplicar políticas na rota. O servidor continua responsável por autorizar cada operação e cada campo. Os filtros por operação selecionam o flow e suas políticas.`,
        },
        {
          id: "como-funciona",
          title: "Como Funciona",
          body: `Defina o caminho e os métodos HTTP aceitos pela rota. Por exemplo, uma rota \`POST /graphql\` pode receber tanto consultas quanto mutações.

Use os plugins \`graphql-depth-limit\` e \`graphql-complexity\` para limitar o custo das consultas. Avalie \`graphql-allowlist\` para restringir consultas e \`graphql-introspection-guard\` para controlar introspecção. Teste cada política com as requisições reais dos seus clientes.`,
        },
        {
          id: "casos-de-uso",
          title: "Casos de Uso",
          body: `Use uma rota HTTP para autenticar chamadas, limitar a taxa de requisições e monitorar o tráfego de uma API GraphQL. Na migração de REST para GraphQL, mantenha caminhos HTTP distintos até que os clientes adotem o novo endpoint.`,
        },
      ],
    },
    // ── 2. Roteamento GraphQL ──────────────────────────────────────────
    {
      slug: "roteamento-graphql",
      title: "Roteamento por Operação GraphQL",
      description:
        "Direcione cada operação GraphQL a um flow pelo tipo, nome e campos raiz.",
      icon: "GitBranch",
      tags: ["graphql", "roteamento", "operação", "vars", "matching"],
      content: [
        {
          id: "matching-graphql",
          title: "Matching de Operações GraphQL",
          body: `Em **GraphQL Matching**, um flow aceita só as operações que você descreve:

- **Operation**: \`query\` ou \`mutation\`. *Any* deixa o tipo livre e aplica as outras condições preenchidas.
- **Operation Name**: o nome da operação, como \`GetUser\` em \`query GetUser { ... }\`.
- **Root Fields**: os campos que a operação pode selecionar na raiz. A operação é aceita só se **todos** os campos raiz dela estiverem na lista. Os fragments da raiz contam pelos campos que selecionam, e os aliases não mudam o nome do campo.

Os campos preenchidos precisam valer juntos. Um flow com filtro é avaliado antes dos flows sem filtro no mesmo caminho. A requisição que ele não aceita segue para esses flows, ou recebe 404 se não houver nenhum. Assim, um flow sem filtro funciona como o padrão do caminho.

O API Gateway lê a operação:

- dos parâmetros \`query\` e \`operationName\` de um \`GET\` sem corpo e sem Content-Type \`application/json\` ou \`application/graphql\`;
- do corpo de um \`POST\` \`application/json\` (campos \`query\` e \`operationName\`) ou \`application/graphql\`, até 1 MiB.

Com várias operações no documento, vale a que o \`operationName\` indica. Uma requisição que o servidor poderia ler de outro jeito não é aceita por nenhum filtro. Isso vale para várias operações sem \`operationName\`, um \`query\` ou \`operationName\` repetido, um \`POST\` que também os traga na URL, um lote (array JSON) e um documento que não é GraphQL válido.

O deploy recusa o filtro explícito \`subscription\`, nomes inválidos e campos de filtro desconhecidos com HTTP 422 (\`GRAPHQL_MATCH_INVALID\`). Use \`root_fields\` no JSON. Em *Any*, uma operação \`subscription\` enviada por HTTP também pode satisfazer as condições de nome e campos raiz.`,
        },
        {
          id: "exemplos-roteamento",
          title: "Exemplos de Roteamento",
          body: `Leitura e escrita com políticas diferentes no mesmo \`POST /graphql\`:

| Flow | Operation | Root Fields | Políticas |
|------|-----------|-------------|-----------|
| Leitura | query | \`users, posts\` | cache, limite alto |
| Cadastro | mutation | \`addUser\` | autenticação, limite baixo |
| Padrão | (sem filtro) | | autenticação, limite baixo |

\`{ users { id } }\` vai para **Leitura**. \`{ users { id } secret }\` seleciona um campo fora da lista e vai para **Padrão**. \`mutation { addUser(name: "a") { id } }\` vai para **Cadastro**.

Os filtros escolhem o flow e as políticas dele. Quem decide se a operação pode ser executada continua sendo o servidor GraphQL. Combine os filtros com \`graphql-allowlist\`, \`graphql-depth-limit\` e a autorização do servidor.`,
        },
        {
          id: "como-funciona-vars",
          title: "Como Funciona Internamente",
          body: `No deploy, o backend traduz \`entrypoint.graphql\` em condições \`vars\` da rota, somadas às de versão:

\`\`\`json
[["graphql_operation", "==", "query"],
 ["graphql_name", "==", "GetUser"],
 ["graphql_root_fields", "in", ["users", "posts"]]]
\`\`\`

A rota de um flow com filtro recebe prioridade 1 (ou -1, na versão padrão), à frente da prioridade 0 (ou -2) dos flows sem filtro.

O data plane calcula as variáveis \`graphql_operation\`, \`graphql_name\` (vazio para uma operação anônima) e \`graphql_root_fields\` (uma lista) uma vez por requisição. Elas também podem ser usadas em \`vars\` de rotas, de platform flows e de plugins como \`traffic-split\`. Em uma lista, \`has\` verifica se ela contém o valor, e \`in\` verifica se todos os elementos dela estão no valor. Para ler um \`POST\`, o API Gateway lê o corpo antes de escolher a rota, só quando uma rota ou flow do caminho usa essas variáveis. Nesses caminhos, um \`POST\` GraphQL enviado sem Content-Length (chunked) com mais de 64 KiB recebe 413, como nas rotas cujos plugins leem o corpo.`,
        },
      ],
    },
    // ── 3. Depth Limit ─────────────────────────────────────────────────
    {
      slug: "graphql-depth-limit",
      title: "GraphQL Depth Limit",
      description:
        "Limite a profundidade de nesting de queries GraphQL para prevenir ataques de profundidade excessiva.",
      icon: "Layers",
      tags: ["graphql", "segurança", "depth", "nesting", "plugin"],
      content: [
        {
          id: "visao-geral",
          title: "Visão Geral",
          body: `O plugin **Depth Limit** protege seu backend GraphQL contra queries com nesting excessivo. Queries profundamente aninhadas podem causar:

- Carga exponencial no banco de dados (N+1 queries multiplicados por cada nível)
- Consumo excessivo de memória no resolver
- Timeouts que degradam a experiência de todos os usuários

O plugin analisa o body da requisição, conta a profundidade máxima de chaves \`{ }\` (ignorando conteúdo dentro de strings) e rejeita ou loga queries que excedem o limite configurado.

**Exemplo de query com profundidade 4:**

\`\`\`graphql
query {          # depth 1
  users {        # depth 2
    posts {      # depth 3
      comments { # depth 4
        author {
          name
        }
      }
    }
  }
}
\`\`\``,
        },
        {
          id: "configuracao",
          title: "Configuração",
          body: `**max_depth** (inteiro, padrão: 10)

Profundidade máxima permitida. Valores recomendados:
- **5-7** para APIs públicas
- **10-15** para APIs internas
- **3-5** para endpoints GraphQL muito restritos

**action** (string, padrão: "reject")

Ação quando o limite é excedido:
- \`reject\` — retorna HTTP 400 com mensagem de erro
- \`log\` — apenas loga o aviso, permite a requisição

> **Dica:** Comece com \`action: "log"\` e um limite generoso para descobrir a profundidade real das queries dos seus clientes. Depois ajuste para \`reject\` com o limite adequado.`,
        },
        {
          id: "exemplos",
          title: "Exemplos de Configuração",
          body: `**API Pública — Limite estrito**

\`\`\`json
{
  "max_depth": 5,
  "action": "reject"
}
\`\`\`

Rejeita qualquer query com mais de 5 níveis de nesting. Ideal para APIs expostas na internet.

**Modo de Auditoria — Descoberta**

\`\`\`json
{
  "max_depth": 8,
  "action": "log"
}
\`\`\`

Loga queries profundas sem bloquear. Use durante o período de descoberta para entender o padrão de uso.

**Resposta de erro (quando rejeitado):**

\`\`\`json
{
  "message": "GraphQL query depth (7) exceeds maximum of 5"
}
\`\`\`

O status HTTP retornado e **400 Bad Request**.`,
        },
      ],
    },
    // ── 4. Complexity Limit ────────────────────────────────────────────
    {
      slug: "graphql-complexity",
      title: "GraphQL Complexity Limit",
      description:
        "Análise de custo por campo com pesos configuráveis e multiplicadores de lista.",
      icon: "Calculator",
      tags: ["graphql", "segurança", "complexity", "custo", "plugin"],
      content: [
        {
          id: "visao-geral",
          title: "Visão Geral",
          body: `O plugin **Complexity Limit** vai além do limite de profundidade e avalia o custo total de uma query GraphQL. Enquanto o depth limit pega queries profundas, o complexity limit pega queries **largas** — aquelas que buscam muitos campos ou listas grandes.

**Como funciona:**

1. O plugin escaneia a query buscando nomes de campos
2. Cada campo recebe um custo (configurável ou padrão)
3. Argumentos de lista (ex: \`first: 100\`) atuam como multiplicadores
4. O custo total é a soma de (custo_campo x multiplicador) para todos os campos
5. Se o total exceder o máximo, a requisição é rejeitada ou logada

**Exemplo:**

\`\`\`graphql
query {
  users(first: 100) {   # custo: 1 x 100 = 100
    name                 # custo: 1
    posts(first: 50) {   # custo: 1 x 50 = 50
      title              # custo: 1
      comments {         # custo: 1
        body             # custo: 1
      }
    }
  }
}
# Total: ~154
\`\`\``,
        },
        {
          id: "configuracao",
          title: "Configuração",
          body: `**max_complexity** (inteiro, padrão: 1000)

Custo máximo total permitido. Valores recomendados:
- **200-500** para APIs públicas
- **1000-2000** para APIs internas
- **100-200** para endpoints muito restritos

**default_field_cost** (inteiro, padrão: 1)

Custo padrão atribuído a cada campo que não tem custo específico.

**field_costs** (objeto, padrão: {})

Mapa de nomes de campo para custos específicos. Use para atribuir custos maiores a campos que envolvem operações caras:

\`\`\`json
{
  "field_costs": {
    "search": 10,
    "analytics": 20,
    "export": 50,
    "recommendations": 15
  }
}
\`\`\`

**list_size_argument** (string, padrão: "first")

Nome do argumento usado para detectar tamanho de listas. Comum: \`first\`, \`limit\`, \`count\`, \`pageSize\`.

**action** (string, padrão: "reject")

- \`reject\` — retorna HTTP 400
- \`log\` — apenas loga`,
        },
        {
          id: "estrategia",
          title: "Estratégia de Rollout",
          body: `**Passo 1: Descoberta**

Configure com \`action: "log"\` e um limite alto:

\`\`\`json
{
  "max_complexity": 5000,
  "default_field_cost": 1,
  "action": "log"
}
\`\`\`

Monitore os logs para entender os custos reais das queries dos seus clientes.

**Passo 2: Mapeamento de custos**

Identifique os campos mais caros (busca full-text, joins complexos, chamadas externas) e configure \`field_costs\` adequadamente.

**Passo 3: Enforcement gradual**

Reduza o \`max_complexity\` gradualmente e mude para \`action: "reject"\` quando estiver confiante nos limites.

> **Combinação recomendada:** Use depth limit + complexity limit juntos. O depth limit é rápido e pega ataques óbvios. O complexity limit é mais preciso e pega queries largas que o depth limit não detecta.`,
        },
      ],
    },
    // ── 5. Allowlist (Persisted Queries) ───────────────────────────────
    {
      slug: "graphql-allowlist",
      title: "Query Allowlist (Persisted Queries)",
      description:
        "Restrinja a execução apenas a queries pré-registradas, identificadas por hash MD5.",
      icon: "ListChecks",
      tags: ["graphql", "segurança", "allowlist", "persisted", "hash", "plugin"],
      content: [
        {
          id: "visao-geral",
          title: "Visão Geral",
          body: `O plugin **Query Allowlist** implementa persisted queries — somente queries pré-registradas podem ser executadas. Cada query é normalizada (whitespace colapsado) e hashada (MD5). Se o hash não estiver na lista de permitidas, a requisição é rejeitada (modo enforce) ou logada (modo auditoria).

**Por que usar persisted queries?**

- **Segurança máxima** — atacantes não podem enviar queries arbitrárias
- **Performance previsível** — você sabe exatamente quais queries serão executadas
- **Governança** — cada query nova passa por revisão antes de ser adicionada ao allowlist
- **Prevenção de exfiltração** — impede que dados sensíveis sejam acessados via queries crafted

**Fluxo de trabalho:**

1. Desenvolvedores escrevem queries no frontend
2. CI/CD extrai as queries e gera os hashes MD5
3. Hashes são adicionados à configuração do plugin
4. Em produção, apenas essas queries são permitidas`,
        },
        {
          id: "configuracao",
          title: "Configuração",
          body: `**enforce** (boolean, padrão: false)

- \`false\` — modo auditoria: loga queries desconhecidas mas permite
- \`true\` — modo enforcement: rejeita queries desconhecidas com HTTP 403

**allowed_queries** (array, padrão: [])

Lista de queries permitidas, cada uma com:
- \`name\` (string) — nome legível para referência (ex: "GetUser")
- \`hash\` (string) — hash MD5 da query normalizada

\`\`\`json
{
  "enforce": true,
  "allowed_queries": [
    { "name": "GetCurrentUser", "hash": "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4" },
    { "name": "ListProducts", "hash": "f6e5d4c3b2a1f6e5d4c3b2a1f6e5d4c3" },
    { "name": "CreateOrder", "hash": "1a2b3c4d5e6f1a2b3c4d5e6f1a2b3c4d" }
  ]
}
\`\`\`

> **Dica:** A resposta de rejeição inclui o hash da query enviada, facilitando a adição ao allowlist:
> \`{"message": "GraphQL query not in allowlist", "hash": "abc123..."}\``,
        },
        {
          id: "gerando-hashes",
          title: "Gerando Hashes",
          body: `**Via linha de comando:**

\`\`\`bash
# Normalizar e gerar hash de uma query
echo -n 'query GetUser($id: ID!) { user(id: $id) { id name email } }' | \\
  tr -s '[:space:]' ' ' | sed 's/^ //;s/ $//' | md5sum
\`\`\`

**Via script no CI/CD:**

Extraia queries dos arquivos do frontend (ex: arquivos \`.graphql\` ou template literals) e gere hashes automaticamente durante o build.

**Normalização:**

O plugin normaliza queries antes de hashear:
1. Remove espaços em branco no início e fim
2. Colapsa múltiplos espaços/tabs/newlines em um único espaço

Isso significa que a mesma query formatada de formas diferentes gera o mesmo hash:

\`\`\`graphql
# Estas duas queries geram o MESMO hash:
query { user { name } }

query {
  user {
    name
  }
}
\`\`\`

> **Atenção:** Queries semanticamente equivalentes com campos em ordem diferente geram hashes DIFERENTES. A normalização é apenas de whitespace, não semântica.`,
        },
      ],
    },
    // ── 6. Introspection Guard ─────────────────────────────────────────
    {
      slug: "graphql-introspection-guard",
      title: "Introspection Guard",
      description:
        "Bloqueie queries de introspecção (__schema, __type) em ambientes de produção.",
      icon: "EyeOff",
      tags: ["graphql", "segurança", "introspecção", "schema", "produção", "plugin"],
      content: [
        {
          id: "visao-geral",
          title: "Visão Geral",
          body: `O plugin **Introspection Guard** bloqueia queries de introspecção GraphQL em produção. A introspecção permite que qualquer cliente descubra todo o schema da sua API — tipos, campos, argumentos, relações — o que é útil em desenvolvimento mas perigoso em produção.

**O que a introspecção expõe:**

- Lista completa de todos os tipos e campos
- Argumentos de cada campo com tipos e valores padrão
- Relacionamentos entre tipos
- Descrições de campos (que podem conter informações sensíveis)
- Diretivas customizadas

**Como o plugin funciona:**

1. Lê o body da requisição GraphQL
2. Busca por \`__schema\` ou \`__type\` no texto da query
3. Se encontrar, verifica se a operação está na lista de bypass
4. Se não estiver permitida, rejeita com HTTP 403 ou loga

> **Nota:** Bloquear introspecção é uma das primeiras recomendações de segurança para APIs GraphQL em produção. Ferramentas como GraphQL Voyager e GraphiQL dependem de introspecção para funcionar.`,
        },
        {
          id: "configuracao",
          title: "Configuração",
          body: `**block_introspection** (boolean, padrão: true)

- \`true\` — bloqueia queries com introspecção
- \`false\` — desativa o plugin (permite tudo)

**allowed_operation_names** (array de strings, padrão: [])

Lista de nomes de operação que podem fazer introspecção mesmo quando o bloqueio está ativo. Útil para ferramentas internas:

\`\`\`json
{
  "block_introspection": true,
  "allowed_operation_names": [
    "InternalSchemaCheck",
    "MonitoringIntrospection"
  ],
  "action": "reject"
}
\`\`\`

**action** (string, padrão: "reject")

- \`reject\` — retorna HTTP 403 com mensagem "GraphQL introspection is not allowed"
- \`log\` — apenas loga a tentativa de introspecção

> **Dica:** O plugin verifica o \`operationName\` do body JSON primeiro. Se nao existir, extrai o nome da operacao do texto do query (ex: \`query InternalSchemaCheck { __schema { ... } }\`).`,
        },
        {
          id: "boas-praticas",
          title: "Boas Práticas",
          body: `**1. Sempre habilite em produção**

Introspecção é uma das primeiras coisas que atacantes testam. Mesmo se você não tem dados sensíveis no schema, a informação estrutural ajuda a planejar ataques mais sofisticados.

**2. Use ambientes diferenciados**

- **Desenvolvimento/Staging** — introspecção habilitada (não use este plugin)
- **Produção** — introspecção bloqueada (plugin ativo)

Configure por ambiente usando o sistema de multi-ambiente do API Gateway.

**3. Bypass para tooling interno**

Se você usa ferramentas como Apollo Studio ou schema registry que precisam de introspecção, adicione os nomes de operação delas no \`allowed_operation_names\`. Combine com \`ip-restriction\` para garantir que só IPs internos possam executar essas operações.

**4. Combine com allowlist**

A combinação mais segura é:
1. **Introspection Guard** — bloqueia descoberta do schema
2. **Query Allowlist** — só permite queries conhecidas
3. **Depth Limit** — protege contra queries profundas das queries permitidas
4. **Complexity Limit** — protege contra queries largas

Essa pilha de defesa (defense in depth) garante máxima proteção para sua API GraphQL.`,
        },
      ],
    },
    // ── 7. REST para GraphQL ───────────────────────────────────────────
    {
      slug: "degraphql",
      title: "REST para GraphQL (degraphql)",
      description:
        "Exponha uma operação GraphQL como um endpoint REST: o API Gateway monta a requisição GraphQL.",
      icon: "ArrowLeftRight",
      tags: ["graphql", "rest", "degraphql", "plugin"],
      content: [
        {
          id: "como-funciona",
          title: "Como Funciona",
          body: `O plugin \`degraphql\` guarda um query GraphQL na rota. A cada requisição REST, o API Gateway envia esse query ao upstream GraphQL, com as variáveis tiradas da requisição:

- **GET**: o upstream recebe um GET com os parâmetros \`query\`, \`operationName\` e \`variables\` no lugar dos que o cliente enviou. \`variables\` é um objeto JSON com os parâmetros listados em **Variáveis**, como texto. Um parâmetro repetido vira uma lista, e um sem valor vira \`true\`.
- **POST**: o corpo vira \`{"query", "operationName", "variables"}\`, com Content-Type \`application/json\`, e as variáveis vêm do corpo JSON enviado, nos seus tipos.
- Outros métodos recebem **405**.

Cada variável tem o mesmo nome no REST e no GraphQL. Os parâmetros de caminho (\`/users/:id\`) não são lidos, e a resposta do upstream volta ao cliente como veio.`,
        },
        {
          id: "configuracao",
          title: "Configuração",
          body: `\`\`\`json
{
  "query": "query($id: ID!) { user(id: $id) { id name } }",
  "variables": ["id"]
}
\`\`\`

| Campo | Descrição |
|-------|-----------|
| \`query\` | O query GraphQL, de 1 a 1024 caracteres. Um query que não é GraphQL válido é recusado. |
| \`variables\` | Os parâmetros (GET) ou campos do corpo (POST) enviados como variáveis. |
| \`operation_name\` | A operação a executar. É obrigatório quando o query tem mais de uma definição, operações ou fragments. |
| \`max_req_body_size\` | O maior corpo lido, em bytes (padrão 64 MiB). |

Com essa configuração, \`GET /users?id=7\` chega ao upstream como \`GET\` com \`variables={"id":"7"}\`.`,
        },
        {
          id: "cuidados",
          title: "Cuidados",
          body: `- **Tipos no GET.** Os valores da query string são texto. Servem para variáveis \`ID\` e \`String\`, mas um \`Int\`, \`Float\` ou \`Boolean\` é recusado pelo servidor GraphQL. Para esses tipos, use POST com corpo JSON.
- **Erros.** Um POST que nomeia variáveis e chega sem corpo, ou com um corpo que não é um objeto ou array JSON, recebe 400. Um corpo acima de \`max_req_body_size\` recebe 503.
- **Caminho.** O plugin troca só a query string ou o corpo. Use \`proxy-rewrite\` para mudar o caminho, por exemplo para \`/graphql\`. O deploy de uma API já faz isso para o context path.
- **Proteção.** O upstream recebe sempre o mesmo query. Mantenha a autenticação e o rate limiting na rota.`,
        },
      ],
    },
    // ── 8. Boas Práticas ───────────────────────────────────────────────
    {
      slug: "boas-praticas-graphql",
      title: "Boas Práticas para APIs GraphQL",
      description:
        "Recomendações de segurança, performance e operação para APIs GraphQL no API Gateway.",
      icon: "Shield",
      tags: ["graphql", "boas-praticas", "segurança", "performance"],
      content: [
        {
          id: "seguranca",
          title: "Segurança",
          body: `**1. Defense in Depth**

Nunca dependa de um único mecanismo de proteção. A pilha recomendada para APIs GraphQL públicas:

| Ordem | Plugin | Função |
|-------|--------|--------|
| 1 | key-auth ou jwt-auth | Autenticação |
| 2 | limit-count | Rate limiting |
| 3 | graphql-allowlist | Restringe a queries conhecidas |
| 4 | graphql-depth-limit | Previne nesting excessivo |
| 5 | graphql-complexity | Previne queries caras |
| 6 | graphql-introspection-guard | Bloqueia descoberta do schema |

**2. Sempre bloqueie introspecção em produção**

Mesmo com allowlist habilitado, bloqueie introspecção como defesa adicional.

**3. Use HTTPS**

Queries GraphQL frequentemente contêm dados sensiveis no body (variaveis com tokens, senhas, dados pessoais). Sempre use HTTPS.

**4. Valide inputs no upstream**

Os plugins do gateway fazem análise heurística — não substituem validação de input no servidor GraphQL.`,
        },
        {
          id: "performance",
          title: "Performance",
          body: `**1. Cache**

Evite cache HTTP compartilhado em um endpoint que recebe consultas e mutações. Antes de habilitar cache, confirme que as respostas podem ser reutilizadas e que a chave preserva o isolamento dos dados.

**2. Limite listas**

Configure \`graphql-complexity\` com \`list_size_argument\` para penalizar listas grandes. Um \`users(first: 1000)\` custa muito mais que \`users(first: 10)\`.

**3. Persisted queries para performance**

Além de segurança, persisted queries reduzem o tamanho das requisições. Clientes podem enviar apenas o hash em vez da query completa (se o upstream suportar APQ — Automatic Persisted Queries).

**4. Monitore complexidade**

Use \`action: "log"\` no complexity limit para coletar métricas de custo das queries. Identifique as queries mais caras e otimize seus resolvers.`,
        },
        {
          id: "operacao",
          title: "Operação",
          body: `**1. Rollout gradual**

Sempre comece com \`action: "log"\` em todos os plugins GraphQL. Monitore por 1-2 semanas, ajuste limites, depois mude para \`action: "reject"\`.

**2. Alertas**

Configure alertas no sistema de monitoramento para:
- Taxa alta de rejeições GraphQL (indica clientes quebrando)
- Queries com profundidade ou complexidade próxima do limite (indica necessidade de ajuste)
- Tentativas de introspecção (indica reconhecimento por atacantes)

**3. Documentação para consumidores**

Documente os limites de profundidade e complexidade na documentação da API. Consumidores precisam saber os limites para escrever queries adequadas.

**4. Ambientes diferenciados**

| Ambiente | Introspecção | Allowlist | Depth | Complexity |
|----------|-------------|-----------|-------|------------|
| Dev | Liberado | Desligado | 20 (log) | 5000 (log) |
| Staging | Bloqueado | Auditoria | 10 (reject) | 1000 (reject) |
| Produção | Bloqueado | Enforce | 7 (reject) | 500 (reject) |`,
        },
      ],
    },
  ],
}

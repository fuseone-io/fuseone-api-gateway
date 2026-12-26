// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { DocCategory } from "./types"

export const requestTracingCategory: DocCategory = {
  slug: "request-tracing",
  title: "Request Tracing",
  description: "Rastreamento distribuído de requests com visualização waterfall",
  icon: "Activity",
  articles: [
    {
      slug: "tracing-introducao",
      title: "Introdução ao Tracing",
      description: "O que é o request tracing e como ele funciona no FuseOne",
      icon: "Activity",
      tags: ["tracing", "opentelemetry", "observabilidade", "waterfall"],
      content: [
        {
          id: "o-que-e",
          title: "O que é Request Tracing?",
          body: `O Request Tracing (rastreamento de requests) permite visualizar o caminho completo de uma requisição HTTP através do API Gateway, incluindo:

- **Tempo em cada plugin**: Quanto tempo key-auth, rate-limiting, proxy-rewrite e outros plugins levaram
- **Tempo no upstream**: Quanto o serviço de backend demorou para responder
- **Tempo do gateway**: Overhead do processamento interno do gateway
- **Erros**: Em qual etapa ocorreu um erro

Isso é essencial para identificar gargalos de performance e diagnosticar problemas em produção.`,
        },
        {
          id: "como-funciona",
          title: "Como Funciona",
          body: `Quando o tracing está ativo, o plugin \`fuseone-timing\` mede fases e plugins. O \`opentelemetry\` envia o span com os atributos de tempo ao coletor configurado. O backend recebe OTLP por HTTP em \`POST /v1/traces\`.

A partir dos atributos disponíveis, o backend calcula os intervalos que aparecem como spans filhos na visualização em cascata. A amostragem e a entrega dos lotes influenciam quais requisições aparecem no console.`,
        },
        {
          id: "habilitando",
          title: "Tracing Automático",
          body: `O backend gerencia o fluxo de sistema \`fuseone_platform\` em cada ambiente. Com o tracing ativo, inclui \`fuseone-timing\` e \`opentelemetry\` e configura o endereço do coletor nos metadados do plugin. Verifique se cada data plane consegue alcançar esse endereço.

Consulte a configuração efetiva com \`GET /api/tracing/status\`. Para alterá-la, use o console ou \`PUT /api/tracing/settings\`. As configurações de tracing salvas no banco têm precedência sobre os valores iniciais. A alteração se aplica aos ambientes sem exigir reinício do backend. Confira a revisão recebida pelos data planes.`,
        },
      ],
    },
    {
      slug: "tracing-visualizacao",
      title: "Visualização Waterfall",
      description: "Como interpretar o waterfall de spans e diagnosticar problemas",
      icon: "BarChart3",
      tags: ["waterfall", "spans", "diagnóstico", "performance"],
      content: [
        {
          id: "waterfall",
          title: "Entendendo o Waterfall",
          body: `O waterfall mostra cada span como uma barra horizontal proporcional ao tempo total do request:

- **Barras azuis (Server)**: Processamento principal no gateway (autenticação, políticas e processamento da resposta)
- **Barras verdes (Client)**: Chamadas para o upstream/backend
- **Barras cinzas (Internal)**: Processamento interno de plugins
- **Barras vermelhas (Error)**: Spans que terminaram com erro

Cada barra mostra:
- Nome do span: o nome do plugin (ex: \`key-auth\`) ou da fase (ex: \`Upstream TTFB\`)
- Duração em milissegundos
- Porcentagem do tempo total`,
        },
        {
          id: "diagnostico",
          title: "Diagnosticando Problemas",
          body: `Use o waterfall para identificar:

**Upstream lento**: Se a barra do upstream ocupa >80% do tempo, o problema está no serviço de backend, não no gateway.

**Plugin lento**: Se um plugin específico (ex: forward-auth) está demorando, considere otimizar ou remover.

**Muitos plugins**: Se há muitos spans de plugins pequenos que juntos somam muito tempo, considere consolidar ou remover plugins desnecessários.

**Erros**: Spans vermelhos indicam onde o erro ocorreu. Clique no span para ver os atributos detalhados.`,
        },
      ],
    },
    {
      slug: "tracing-configuracao",
      title: "Configuração do Tracing",
      description: "Parâmetros de configuração, amostragem e retenção",
      icon: "Settings",
      tags: ["configuração", "sample-rate", "retenção", "postgresql"],
      content: [
        {
          id: "env-vars",
          title: "Variáveis de Ambiente",
          body: `Estas variáveis definem os valores iniciais do backend. Confira também a configuração salva no console.

| Variável | Padrão | Descrição |
|----------|--------|-----------|
| \`TRACING_ENABLED\` | \`true\` | Habilita/desabilita o tracing |
| \`TRACING_SAMPLE_RATE\` | \`1.0\` | Taxa de amostragem (0.0 a 1.0) |
| \`TRACING_RETENTION_DAYS\` | \`7\` | Dias de retenção dos traces |
| \`TRACING_BUFFER_SIZE\` | \`1000\` | Tamanho do buffer interno |
| \`TRACING_FLUSH_INTERVAL_SEC\` | \`5\` | Intervalo de flush em segundos |`,
        },
        {
          id: "retencao",
          title: "Retenção e Performance",
          body: `A limpeza periódica segue \`retention_days\`. Dimensione o armazenamento a partir da taxa de traces efetivamente recebidos, do tamanho médio gravado por trace e da retenção. Considere a sobrecarga de índices e o backend de armazenamento usado.

Por exemplo, 100 traces gravados por segundo representam 8,64 milhões de traces por dia. Com 2 a 5 kB por trace, a estimativa fica entre 17,28 e 43,2 GB por dia antes de índices e compressão.`,
        },
      ],
    },
    {
      slug: "tracing-troubleshooting",
      title: "Troubleshooting com Traces",
      description: "Cenários práticos de diagnóstico usando o request tracing",
      icon: "Search",
      tags: ["troubleshooting", "diagnóstico", "latência", "erros", "timeout"],
      content: [
        {
          id: "cenario-latencia",
          title: "Cenário: Latência Alta",
          body: `**Sintoma**: Requests demorando mais de 2 segundos.

**Como investigar**:
1. Vá em **Monitoring > Traces**
2. Filtre por **Duration > 2000ms**
3. Clique em um trace para abrir o waterfall
4. Identifique qual span ocupa a maior parte do tempo:

- **Upstream domina (>80%)**: O backend está lento. Verifique o serviço de destino, banco de dados, ou dependências externas.
- **Plugin domina**: Um plugin específico está causando overhead. Plugins como \`forward-auth\` fazem chamadas HTTP extras e podem adicionar latência significativa.
- **Gateway overhead alto**: Se o tempo fora dos spans de plugin/upstream é alto, verifique a carga de CPU dos data planes e se o número de réplicas é suficiente para o tráfego.

**Dica**: Use o filtro de duration para encontrar os requests mais lentos e compare o waterfall de um request lento com um rápido da mesma rota.`,
        },
        {
          id: "cenario-erros",
          title: "Cenário: Erros 5xx Intermitentes",
          body: `**Sintoma**: Alguns requests retornam 502/503/504 esporadicamente.

**Como investigar**:
1. Filtre por **Status: Errors (5xx)**
2. Abra vários traces com erro
3. No waterfall, procure spans vermelhos (error)

**Padrões comuns**:
- **502 Bad Gateway**: O span do upstream mostra erro — o backend retornou resposta inválida ou a conexão foi recusada. Verifique se o upstream está saudável.
- **503 Service Unavailable**: O circuit breaker (\`api-breaker\` plugin) pode ter aberto. Verifique o span do plugin.
- **504 Gateway Timeout**: O span do upstream mostra duração igual ao timeout configurado. O backend demorou demais. Aumente o timeout ou otimize o backend.

**Dica**: Compare o trace com erro com um trace bem-sucedido da mesma rota para identificar a diferença.`,
        },
        {
          id: "cenario-auth",
          title: "Cenário: Falhas de Autenticação",
          body: `**Sintoma**: Requests retornando 401/403 inesperadamente.

**Como investigar**:
1. Filtre por **Status: 4xx**
2. Abra o trace e procure o span do plugin de autenticação
3. Confira qual plugin de autenticação respondeu: a resposta para no plugin que recusou a credencial, e os plugins seguintes não aparecem no waterfall

**Plugins de auth e seus spans**:
- \`key-auth\`: Verifica o header \`apikey\` (ou o configurado). Uma chave ausente ou desconhecida resulta em 401.
- \`jwt-auth\`: Valida o JWT. Token expirado ou assinatura inválida resultam em 401.
- \`basic-auth\`: HTTP Basic. Usuário ou senha incorretos resultam em 401.
- \`forward-auth\`: Chamada HTTP ao serviço de autenticação. A duração do span inclui essa chamada, e o status devolvido por ele é repassado ao cliente.

**Dica**: Se o \`forward-auth\` está retornando 401, verifique também o trace do serviço de auth (se ele também tiver tracing habilitado).`,
        },
        {
          id: "cenario-rate-limit",
          title: "Cenário: Rate Limiting Inesperado",
          body: `**Sintoma**: Requests retornando 429 Too Many Requests quando não deveria.

**Como investigar**:
1. Filtre por **Status: 4xx** e procure traces com status 429
2. Abra o trace e localize o span \`limit-count\` ou \`limit-req\`: o waterfall termina nele quando o plugin recusa a requisição
3. Confira o limite e a janela configurados no plugin da rota. Os headers de resposta \`X-RateLimit-Limit\` e \`X-RateLimit-Remaining\` do \`limit-count\` mostram o limite e o que resta da janela

**Causas comuns**:
- Limite muito baixo para o tráfego real
- Janela de tempo muito curta
- Consumer ID incorreto (todos os requests caindo no mesmo bucket)
- Contadores locais a cada data plane (política \`local\`) quando há várias réplicas: use a política \`redis\` para um limite compartilhado

**Dica**: Compare o trace com 429 com requests normais para verificar se o consumer_id está sendo identificado corretamente.`,
        },
      ],
    },
  ],
}

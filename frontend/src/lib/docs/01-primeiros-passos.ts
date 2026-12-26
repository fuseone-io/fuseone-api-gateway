// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { DocCategory } from "./types"

export const primeirosPassosCategory: DocCategory = {
  slug: "primeiros-passos",
  title: "Primeiros Passos",
  description:
    "Aprenda os fundamentos do FuseOne API Gateway: o que ele faz, como instalar e como criar sua primeira API.",
  icon: "Rocket",
  articles: [
    {
      slug: "visao-geral",
      title: "Visão Geral",
      description:
        "Entenda o que é o FuseOne API Gateway, sua arquitetura e principais capacidades.",
      icon: "Info",
      tags: ["introdução", "arquitetura", "overview"],
      content: [
        {
          id: "o-que-e",
          title: "O que é o FuseOne API Gateway?",
          body: `O **FuseOne API Gateway** é uma plataforma completa para gerenciamento do ciclo de vida de APIs. Ele atua como ponto central de entrada para todas as requisições destinadas aos seus serviços, oferecendo controle total sobre roteamento, segurança, transformação e observabilidade.

Com o FuseOne você pode:

- Criar e publicar APIs de forma visual, sem necessidade de editar arquivos de configuração manualmente
- Aplicar políticas de segurança como autenticação, rate limiting e restrição de IP
- Monitorar o tráfego em tempo real com métricas detalhadas de latência, volume e erros
- Gerenciar o ciclo de vida completo das APIs, desde o rascunho até a depreciação
- Configurar balanceamento de carga inteligente entre múltiplos upstreams

> **Nota:** O FuseOne API Gateway combina um dashboard moderno com um gateway de alta performance, oferecendo o melhor dos dois mundos: facilidade de uso e desempenho em produção.`,
        },
        {
          id: "arquitetura",
          title: "Arquitetura da Plataforma",
          body: `A plataforma FuseOne é composta pelos seguintes componentes:

- **Data planes (API Gateway)** — O proxy reverso de alta performance que processa todas as requisições. Cada data plane executa as políticas configuradas (autenticação, rate limiting, transformação, etc.), encaminha o tráfego para os upstreams e expõe métricas Prometheus em \`/metrics\`. Ele não acessa o banco de dados.
- **Control plane** — Serviço do backend que envia a configuração de cada ambiente aos data planes, por gRPC com mTLS. Cada data plane recebe a revisão mais recente e informa qual revisão aplicou.
- **Dashboard (Frontend)** — Interface web construída com Next.js e shadcn/ui. Permite gerenciar APIs, configurar políticas, visualizar métricas e administrar usuários.
- **Backend API** — Servidor Go que atende o dashboard. Grava a configuração do gateway e gerencia usuários, permissões, audit log e configurações do sistema.
- **PostgreSQL** — Banco de dados que guarda a configuração do gateway de cada ambiente (rotas, upstreams, consumers, políticas), além de usuários, roles, auditoria e preferências.

> **Dica:** O PostgreSQL é a fonte da verdade da configuração. Ao implantar uma API, o backend grava os recursos do gateway. Cada alteração desses recursos gera uma revisão, que o control plane envia aos data planes sem reiniciá-los. Em **Monitoramento > Gateway** você vê a revisão que cada data plane está servindo.`,
        },
        {
          id: "capacidades",
          title: "Principais Capacidades",
          body: `O FuseOne API Gateway oferece um conjunto abrangente de funcionalidades organizadas em categorias:

### Roteamento Inteligente
Suporte a roteamento por host, URI, métodos HTTP, headers e parâmetros de query. Inclui suporte a expressões regulares, wildcards e variáveis de rota.

### Segurança
Autenticação via API Key, JWT, Basic Auth, OpenID Connect e Forward Auth. Proteção contra abusos com rate limiting, restrição por IP e bloqueio de URIs maliciosas.

### Controle de Tráfego
Balanceamento de carga com algoritmos roundrobin, consistent hashing, EWMA e least connections. Cache de proxy, traffic splitting para deploys canary e circuit breaker.

### Transformação
Reescrita de requisições e respostas, transcodificação gRPC-REST, injeção de falhas para testes de resiliência e composição de APIs.

### Observabilidade
Métricas detalhadas por rota, consumidor e upstream. Integração com loggers HTTP, Kafka, Elasticsearch e outros destinos. Dashboard de monitoramento em tempo real.

### AI Gateway
Proxy inteligente para modelos de IA (OpenAI, Anthropic, etc.) com suporte a multi-provider, fallback automático, guardrails de prompt e controle de custos.`,
        },
        {
          id: "navegacao",
          title: "Navegando pelo Dashboard",
          body: `O dashboard do FuseOne é organizado nas seguintes áreas principais, acessíveis pela barra lateral:

- **Dashboard** — Visão geral com métricas agregadas: total de requisições, latência média, taxa de erros e APIs ativas.
- **APIs** — Listagem e gerenciamento de todas as APIs (rotas) configuradas. Aqui você cria, edita e remove rotas.
- **Monitoramento** — Gráficos detalhados de tráfego, analytics por rota e sistema de alertas.
- **Promotions** — Gerenciamento de promoção de configurações entre ambientes (dev, staging, produção).
- **Reports** — Geração de relatórios de uso e performance das APIs.
- **Configurações** — Administração de usuários, roles, ambientes, conexões OAuth e preferências do sistema.

> **Dica:** Use o campo de busca no topo da barra lateral para encontrar rapidamente qualquer seção do dashboard. Você também pode colapsar a barra lateral clicando no ícone de menu para ter mais espaço de trabalho.`,
        },
      ],
    },
    {
      slug: "instalacao",
      title: "Instalação e Configuração",
      description:
        "Guia completo para instalar e configurar o FuseOne API Gateway no seu ambiente de desenvolvimento.",
      icon: "Download",
      tags: ["instalação", "docker", "configuração"],
      content: [
        {
          id: "pre-requisitos",
          title: "Pré-requisitos",
          body: `Use Docker 24+ com Compose v2, Go 1.24.1 ou superior, Node.js 22, pnpm, Make, OpenSSL e curl. Reserve memória para compilar o gateway em Rust no Docker. O comando \`make dev\` usa Air se estiver disponível e pode iniciar o backend com \`go run\`.

Execute os comandos a partir da raiz do repositório.`,
        },
        {
          id: "infraestrutura",
          title: "Configuração inicial",
          body: `Prepare os dois aplicativos web e crie o arquivo local apenas se ele ainda não existir.

\`\`\`bash
test -f .env || cp .env.example .env
(cd frontend && pnpm install --frozen-lockfile)
(cd developer-portal && pnpm install --frozen-lockfile)
\`\`\`

Na primeira instalação, edite o \`.env\` antes de iniciar o banco. Execute \`openssl rand -hex 32\` três vezes e use um valor diferente para cada variável.

- \`DB_PASSWORD\` define a senha inicial do PostgreSQL.
- \`JWT_SECRET\` assina os tokens do console.
- \`GATEWAY_CONFIG_KEY\` protege os segredos gravados no banco. Guarde a chave com segurança para restaurar os backups.

Se já houver dados, preserve a senha e as chaves existentes. Confira se \`METRICS_SCRAPE_URL\` aponta para \`http://localhost:9095/metrics\` no desenvolvimento local. Não publique o \`.env\`. Os comandos a seguir executam esse arquivo no shell. Use apenas um arquivo de confiança que você revisou.`,
        },
        {
          id: "configuracao-env",
          title: "Terminal 1 — Banco, backend e console",
          body: `Exporte as variáveis para o backend que roda no host. Mantenha este terminal aberto.

\`\`\`bash
set -a
. ./.env
set +a
make dev
\`\`\`

O backend aplica as migrações e cria o ambiente padrão. Aguarde a inicialização da API administrativa em \`http://localhost:8080\` antes de emitir o certificado do data plane. Abra o console em \`http://localhost:3000\`. Na instalação nova, entre com \`admin\` e \`changeme\` e altere a senha imediatamente.`,
        },
        {
          id: "iniciando-servicos",
          title: "Terminal 2 — Control plane e gateway",
          body: `Exporte as mesmas variáveis no segundo terminal. A primeira compilação pode levar alguns minutos.

\`\`\`bash
set -a
. ./.env
set +a
make infra-gw
curl --retry 10 --retry-connrefused -fsS http://localhost:9095/metrics
\`\`\`

O comando prepara os certificados locais e inicia o control plane e o data plane. O Compose publica o proxy HTTP na porta \`9081\` e as métricas na \`9095\`. A porta \`9443\` do control plane recebe conexões gRPC com mTLS dos data planes. Confira a revisão aplicada em **Monitoramento > Gateway**.`,
        },
      ],
    },
    {
      slug: "primeiro-api",
      title: "Criando sua Primeira API",
      description:
        "Tutorial passo a passo para criar, configurar e testar sua primeira API no FuseOne.",
      icon: "Zap",
      tags: ["tutorial", "guia-rápido", "api"],
      content: [
        {
          id: "criar-rota",
          title: "Passo 1: Criando uma Rota",
          body: `Em **APIs**, crie uma API chamada \`minha-primeira-api\` no ambiente padrão. Defina o caminho de contexto \`/produtos\` e escolha a versão \`v1\` com versionamento pelo caminho.

Crie um fluxo com URI \`/1\` e métodos \`GET\` e \`POST\`. Deixe o host em branco para este teste local. O caminho publicado será \`/v1/produtos/1\`. Evite repetir o contexto ou a versão na URI do fluxo.`,
        },
        {
          id: "configurar-upstream",
          title: "Passo 2: Configurando o Upstream",
          body: `Escolha um serviço de teste acessível de dentro do contêiner do gateway. Para este exemplo, use um serviço HTTP que responda 200 às requisições GET. Se ele estiver na máquina de desenvolvimento, escutando na porta 3002 em uma interface acessível ao Docker, adicione um nó com host \`host.docker.internal\`, porta \`3002\` e peso \`1\`. Selecione \`roundrobin\`.

Dentro do contêiner, \`127.0.0.1\` aponta para o próprio gateway. Ajuste o host e a porta conforme o seu serviço.`,
        },
        {
          id: "adicionar-auth",
          title: "Passo 3: Adicionando Autenticação",
          body: `Para proteger sua API, adicione uma política de autenticação. A forma mais simples é usar **Key Auth** (autenticação por chave de API):

1. No editor de fluxo da rota, clique em **Adicionar Política**
2. Na galeria de políticas, selecione **Key Auth** na categoria **Autenticação**
3. Configure os parâmetros:
   - **Header**: \`X-API-Key\` (header onde o consumidor envia a chave)

A política será adicionada ao pipeline de requisição. Toda chamada que não incluir uma chave válida no header especificado receberá uma resposta \`401 Unauthorized\`.

### Criando um Consumidor
Para que a autenticação funcione, você precisa criar pelo menos um **consumidor** com uma chave:

1. Acesse a seção de consumidores no gateway
2. Crie um consumidor com username \`app-mobile\`
3. Adicione a credencial key-auth com uma chave, por exemplo: \`minha-chave-secreta-123\`

Salve e faça o deploy da API no ambiente padrão. Aguarde a aplicação da revisão pelo data plane. As requisições com o header \`X-API-Key: minha-chave-secreta-123\` serão autenticadas e associadas ao consumidor \`app-mobile\`.

> **Dica:** Em produção, prefira usar **JWT Auth** ou **OpenID Connect** para autenticação mais robusta. Key Auth é ideal para integração entre serviços internos.`,
        },
        {
          id: "testar-api",
          title: "Passo 4: Testando a API",
          body: `Com a rota criada e a autenticação configurada, vamos testar a API usando \`curl\`:

### Teste sem autenticação (deve retornar 401)
\`\`\`bash
curl -i http://localhost:9081/v1/produtos/1
\`\`\`
Resposta esperada: \`HTTP/1.1 401 Unauthorized\`

### Teste com autenticação válida
\`\`\`bash
curl -i -H "X-API-Key: minha-chave-secreta-123" http://localhost:9081/v1/produtos/1
\`\`\`
Resposta esperada: \`HTTP/1.1 200 OK\` com o corpo da resposta do seu serviço backend.

### Teste com método não permitido (deve retornar 404)
\`\`\`bash
curl -i -X DELETE -H "X-API-Key: minha-chave-secreta-123" http://localhost:9081/v1/produtos/1
\`\`\`
O 404 pressupõe que nenhuma outra rota aceite DELETE nesse caminho. Use o endereço de entrada configurado no seu ambiente fora do Compose local.`,
        },
        {
          id: "monitorar",
          title: "Passo 5: Monitorando Métricas",
          body: `Após fazer algumas requisições de teste, acesse a seção de monitoramento para visualizar as métricas da sua API:

1. Na barra lateral, acesse **Monitoramento**
2. Na aba **Analytics**, você verá gráficos de:
   - **Requisições por segundo** — Volume de tráfego ao longo do tempo
   - **Latência** — Tempo de resposta em percentis (p50, p95, p99)
   - **Status HTTP** — Distribuição de códigos de resposta (2xx, 4xx, 5xx)
   - **Tráfego por rota** — Comparativo entre suas APIs

3. Use o seletor de período para ajustar o intervalo de tempo (última hora, últimas 24h, últimos 7 dias)

Você também pode acessar métricas específicas de uma rota pela página de detalhes da API:

1. Acesse **APIs** e clique na sua rota
2. Navegue até a aba **Analytics**
3. Veja métricas isoladas daquela rota específica

> **Dica:** Configure alertas na aba **Alertas** do monitoramento para ser notificado quando a taxa de erros ultrapassar um limite ou a latência ficar acima do aceitável. Isso permite resposta rápida a incidentes.`,
        },
      ],
    },
  ],
}

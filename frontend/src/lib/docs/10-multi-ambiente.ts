// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { DocCategory } from "./types"

export const multiAmbienteCategory: DocCategory = {
  slug: "multi-ambiente",
  title: "Multi-Ambiente",
  description:
    "Gerencie ambientes isolados (dev, staging, produção) e promova APIs entre eles com segurança.",
  icon: "Layers",
  articles: [
    {
      slug: "ambientes",
      title: "Gerenciando Ambientes",
      description:
        "Entenda o conceito de ambientes, como criar e configurar cada um deles e alternar entre eles no dashboard.",
      icon: "Layers",
      tags: ["ambientes", "dev", "staging", "produção"],
      content: [
        {
          id: "o-que-sao-ambientes",
          title: "O que são Ambientes",
          body: `Cada ambiente guarda seus próprios recursos de gateway, como rotas, serviços, upstreams e consumidores. Os certificados vinculam os data planes ao ambiente que devem atender.

Use ambientes distintos para desenvolvimento, homologação e produção. A definição editável de cada API é compartilhada. O deploy publica recursos no ambiente escolhido e registra ali uma cópia da definição implantada.`,
        },
        {
          id: "criando-ambientes",
          title: "Criando e Configurando Ambientes",
          body: `Em **Configurações > Ambientes**, crie o ambiente com nome, descrição, cor e os endereços de métricas. O console gera o identificador \`slug\`. Em chamadas diretas à API administrativa, informe explicitamente \`name\` e \`slug\`. Use um slug único e estável para identificar o ambiente em backups.

\`\`\`http
POST /api/environments
{
  "name": "Homologação",
  "slug": "staging",
  "description": "Ambiente de homologação",
  "metrics_url": "http://gw-staging:9091/metrics",
  "color": "#f59e0b"
}
\`\`\`

Na criação, espere HTTP 201. Para servir tráfego, emita um certificado de data plane para esse ambiente e configure a conexão com o control plane.`,
        },
        {
          id: "seletor-de-ambiente",
          title: "Alternando entre Ambientes no Dashboard",
          body: `Use o seletor para trabalhar com os recursos do gateway do ambiente escolhido. Confira o ambiente de destino na hora de implantar ou promover a API.

Editar a definição de uma API muda o que pode ser publicado no próximo deploy em qualquer ambiente. As configurações de sistema, como tracing, também podem afetar vários ambientes.`,
        },
        {
          id: "conexao-gateway",
          title: "Conexão com o Gateway por Ambiente",
          body: `O control plane lê o PostgreSQL e envia revisões aos data planes por gRPC com mTLS. Em **Monitoramento > Gateway**, confira o último contato e a revisão aplicada por cada data plane. O teste de conexão do cadastro apenas confirma que o ambiente existe.

- Em \`metrics_url\`, liste os endereços privados de \`/metrics\`, separados por vírgula, um por réplica. O backend usa essa lista para a saúde do gateway. **Configurações > Conexão** mostra os resultados e eventuais falhas de leitura.
- Para os coletores integrados de HTTP e IA, configure também \`METRICS_SCRAPE_URL\` no processo do backend com as URLs de todos os ambientes a coletar. Use os mesmos endereços do cadastro e reinicie o backend depois de alterar essa variável.
- Declare cada URL em um único ambiente. Quando nenhum ambiente ou mais de um declara uma origem, a amostra fica sem associação e aparece na visão do ambiente padrão.`,
        },
      ],
    },
    {
      slug: "promocoes",
      title: "Promoção de APIs entre Ambientes",
      description:
        "Aprenda o fluxo de promoção de configurações entre ambientes, visualização de diffs e aprovação.",
      icon: "ArrowUpCircle",
      tags: ["promoção", "deploy", "diff", "aprovação"],
      content: [
        {
          id: "fluxo-de-promocao",
          title: "Fluxo de Promoção",
          body: `A promoção trata de uma API por vez. Informe a definição, a origem e o destino. Revise o pedido, registre a decisão e execute o deploy após a aprovação.

> **A execução implanta o snapshot aprovado.** O destino recebe exatamente a definição revisada no pedido, mesmo que a API tenha sido editada depois da aprovação. Essas edições continuam na definição editável, pendentes de deploy, e não chegam ao destino. Para promovê-las, implante as mudanças na origem e abra um novo pedido.`,
        },
        {
          id: "visualizacao-diff",
          title: "Visualização de Diferenças (Diff)",
          body: `O pedido guarda em \`definition_snapshot\` a definição do último deploy na origem. Se essa cópia não existir, usa a definição atual da API.

Quando há uma cópia do último deploy no destino, o serviço tenta compará-la com a do pedido. Confira \`diff_summary\` e revise também a definição completa. A ausência de diff pode indicar um primeiro deploy ou uma falha na comparação.`,
        },
        {
          id: "aprovacao-e-revisao",
          title: "Fluxo de Aprovação",
          body: `Pedidos começam em \`pending\`. O revisor confere os dois ambientes, os upstreams, as políticas e o diff. A decisão aprova (\`approved\`) ou rejeita (\`rejected\`) o pedido.

A execução é uma etapa separada. Depois dela, verifique o estado do pedido (\`deployed\` ou \`failed\`), a revisão aplicada pelos data planes e o resultado de uma chamada de teste no destino. Um pedido revertido fica em \`rolled_back\`.`,
        },
        {
          id: "rollback",
          title: "Rollback de Promoções",
          body: `Ao executar um pedido, o console guarda a implantação que o destino tinha antes dele. **Reverter**, no pedido em \`deployed\`, implanta de novo essa implantação no destino, após uma confirmação, e marca o pedido como \`rolled_back\`. A definição editável da API e a origem não mudam. A reversão fica no log de auditoria, com a API e o ambiente de destino.

A reversão desfaz só a última implantação do destino. Ela é recusada quando:

- o destino recebeu outro deploy ou outra promoção depois do pedido: reverta primeiro a promoção mais recente, que devolve o destino a este pedido;
- o pedido foi a primeira implantação da API no destino: não há para onde voltar, então remova a implantação da API lá;
- o pedido foi executado antes de a implantação anterior ser registrada.

A implantação anterior passa pelas mesmas verificações de um deploy. Um plugin que o gateway não executa mais, por exemplo, recusa a reversão e o pedido continua \`deployed\`.`,
        },
      ],
    },
    {
      slug: "boas-praticas-ambientes",
      title: "Boas Práticas para Multi-Ambiente",
      description:
        "Convenções de nomenclatura, estratégias de configuração, segredos por ambiente e integração CI/CD.",
      icon: "BookOpen",
      tags: ["boas-práticas", "ci-cd", "configuração"],
      content: [
        {
          id: "convencoes-nomenclatura",
          title: "Convenções de Nomenclatura",
          body: `Prefira slugs curtos, como \`dev\`, \`staging\` e \`prod\`, e cores distintas para identificar rapidamente o destino. Nas promoções por API, use os UUIDs dos ambientes retornados por \`GET /api/environments\`.`,
        },
        {
          id: "configuracao-por-ambiente",
          title: "Estratégias de Configuração",
          body: `Antes de executar um pedido, confira o destino de cada upstream na definição atual. A promoção não substitui automaticamente os endereços por valores específicos do destino. Verifique se o data plane tem acesso aos serviços corretos.`,
        },
        {
          id: "segredos-por-ambiente",
          title: "Gerenciamento de Segredos",
          body: `Use credenciais distintas para cada ambiente. Evite incluir valores secretos na definição compartilhada, nos pedidos e nos logs do pipeline. Confira no destino as referências a serviços e credenciais antes de executar.`,
        },
        {
          id: "integracao-ci-cd",
          title: "Integração com CI/CD",
          body: `Autentique as chamadas à API administrativa. As consultas exigem \`apis:read\` e as alterações exigem \`apis:write\`. Envie corpos JSON com \`Content-Type: application/json\`. Substitua os UUIDs pelos valores da instalação.

\`\`\`http
POST /api/promotions
{
  "api_definition_id": "ea370c74-f065-4ec3-9623-d654f8afa2d9",
  "source_env_id": "edf64a18-cf8f-48f5-bf25-738803ef609c",
  "target_env_id": "bd1195cb-ade7-4efe-b65d-cb8ad02faeeb"
}
\`\`\`

Use o ID do pedido em \`GET /api/promotions/{id}\` para consultar os dados da revisão. Para aprovar, envie o pedido abaixo com o ID real no caminho. Para rejeitar, use \`reject\`.

\`\`\`http
POST /api/promotions/{id}/review
{"action":"approve","comment":"Definição e destino conferidos"}
\`\`\`

Aguarde \`approved\` e chame \`POST /api/promotions/{id}/execute\`. Consulte de novo \`GET /api/promotions/{id}\` e valide a implantação no destino.

Para reverter um pedido em \`deployed\`, chame \`POST /api/promotions/{id}/rollback\`. O campo \`target_previous\` do pedido indica o que o destino tinha antes: \`snapshot\` (pode ser revertido), \`none\` (primeira implantação) ou \`null\` (não registrado). Uma reversão recusada responde \`409\` com o código \`ROLLBACK_UNAVAILABLE\` e o motivo.`,
        },
      ],
    },
  ],
}

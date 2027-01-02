// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { DocCategory } from "./types"

export const plansCategory: DocCategory = {
  slug: "plans",
  title: "Planos de Consumo",
  description:
    "Configure grupos de consumidores com limites de taxa e outras políticas comuns.",
  icon: "CreditCard",
  articles: [
    {
      slug: "visao-geral-planos",
      title: "Visão Geral de Planos",
      description:
        "Veja como os planos agrupam consumidores, quais políticas prevalecem e como os limites são contados.",
      icon: "CreditCard",
      tags: ["planos", "consumer-groups", "rate-limit", "políticas", "overview"],
      content: [
        {
          id: "o-que-sao",
          title: "O que são Planos",
          body: `Um plano é um **grupo de consumidores** (consumer group). Ele reúne uma descrição e políticas, em geral \`limit-req\`, \`limit-count\` e \`limit-conn\`, que valem para cada aplicação (consumer) do grupo.

**Exemplos de planos:**

| Plano | Política | Uso |
|-------|----------|-----|
| **free** | \`limit-count\`: 100 requisições por hora | Testes e desenvolvimento |
| **starter** | \`limit-count\`: 1.000 requisições por hora | Produção com tráfego leve |
| **business** | \`limit-req\`: 50 req/s, e \`limit-count\`: 1.000.000 por dia | Tráfego moderado |

**Conceitos principais:**

- **ID do plano** — identificador com letras, dígitos, \`-\` e \`_\` (ex: \`plan-free\`). Use o mesmo ID em todos os ambientes.
- **Descrição** — texto exibido no console e no portal.
- **Políticas** — plugins aplicados a cada membro do plano.
- **Membros** — aplicações atribuídas ao plano à mão ou por uma assinatura aprovada.

Criar ou editar um plano exige a permissão \`consumers:write\`.`,
        },
        {
          id: "como-funciona",
          title: "Como Funciona",
          body: `Para aplicar as políticas do plano, o gateway precisa identificar a aplicação antes de combinar as políticas do consumidor com as da rota. A autenticação pode vir de uma regra global, de um fluxo \`pre\` ou da própria rota. Uma autenticação feita somente no fluxo \`post\` ocorre depois dessa combinação.

**Quando o mesmo plugin está em vários lugares**, a configuração do consumidor prevalece sobre a do plano, e a do plano prevalece sobre a da rota. Por exemplo, um \`limit-count\` no plano substitui o \`limit-count\` da rota para os membros do plano.

Um membro que aponta para um plano inexistente recebe 503.`,
        },
        {
          id: "quem-conta",
          title: "Como o Gateway Conta as Requisições",
          body: `Dentro da política do plano, a **chave** (\`key\`) do plugin determina quais requisições usam o mesmo contador.

- \`remote_addr\` — o endereço IP do cliente. É o valor que o console sugere. Aplicações atrás do mesmo endereço dividem o mesmo limite.
- \`consumer_name\` — a aplicação autenticada. Cada membro do plano tem o seu contador.

O \`limit-req\` exige uma \`key\`. No \`limit-count\` com uma única janela, sem \`key\` vale \`remote_addr\`.

Com \`consumer_name\`, as requisições da mesma aplicação se somam entre as rotas que usam a mesma política do plano. Para cotas independentes, configure o limite em cada rota, sem um grupo de contadores compartilhado nem uma política do plano ou do consumidor que o substitua.

**Onde o contador fica:**

- Com \`policy: local\`, cada instância do gateway tem os seus contadores. É a única política do \`limit-req\` e do \`limit-conn\`.
- Para uma cota dividida entre as instâncias, use uma política Redis do \`limit-count\`.

\`\`\`json
{
  "limit-count": {
    "count": 10000,
    "time_window": 86400,
    "key": "consumer_name",
    "rejected_code": 429
  }
}
\`\`\`

Esse exemplo permite a cada aplicação 10.000 requisições por janela de 24 horas, em cada instância do gateway.

> **Atenção:** Trocar a chave altera quais requisições dividem o limite. Revise as cotas dos planos em uso antes da mudança.`,
        },
      ],
    },
    {
      slug: "configurando-planos",
      title: "Configurando Planos",
      description:
        "Crie planos, atribua aplicações e entenda como mudanças e exclusões chegam ao gateway.",
      icon: "Settings",
      tags: ["planos", "configuração", "rate-limit", "criação", "exclusão"],
      content: [
        {
          id: "criando-plano",
          title: "Criando um Plano",
          body: `Para criar um plano:

1. Acesse **Planos** no menu lateral
2. Clique em **Novo Plano**
3. Em **Nome**, informe o ID do plano. Preencha a **Descrição** se desejar.
4. Adicione as políticas desejadas
5. Clique em **Criar Plano**.

Crie o plano em cada ambiente onde as APIs que o oferecem estão publicadas, com o mesmo ID.

**Exemplo com uma cota por aplicação:**

\`\`\`json
{
  "id": "plan-starter",
  "desc": "Plano Starter - 1000 req/hora por aplicação",
  "plugins": {
    "limit-count": {
      "count": 1000,
      "time_window": 3600,
      "key": "consumer_name",
      "rejected_code": 429,
      "rejected_msg": "Limite do plano excedido."
    }
  }
}
\`\`\``,
        },
        {
          id: "vinculando-aplicacoes",
          title: "Atribuindo Aplicações",
          body: `Há três formas de vincular uma aplicação a um plano.

- **À mão** — em **Aplicações**, edite a aplicação e escolha o **Plano**. Para tirá-la do plano, escolha **Sem plano**.
- **Assinatura do console** — a aprovação com plano atribui o plano à aplicação nos ambientes de publicação ou, antes da primeira publicação, no ambiente padrão. O backend mantém um plano já atribuído à mão. A aplicação continua usando as próprias credenciais. A assinatura, por si só, não controla o acesso às rotas.
- **Assinatura do portal** — a aprovação permite ao desenvolvedor gerar a chave. Com a chave emitida, o backend configura uma aplicação própria da assinatura nos ambientes onde a API está publicada.

A aplicação usa o mesmo plano em todas as rotas que a identificam nessa etapa do processamento. As mudanças entram em vigor quando o gateway recebe a nova configuração. A cada minuto, o backend tenta sincronizar as atribuições pendentes das assinaturas.`,
        },
        {
          id: "excluindo-plano",
          title: "Excluindo um Plano",
          body: `Um plano não pode ser excluído enquanto houver aplicações nele. O diálogo mostra a contagem e desabilita a confirmação nesse caso.

1. Para as aplicações atribuídas à mão, escolha outro plano ou **Sem plano**.
2. Suspenda ou revogue as assinaturas que ainda atribuem o plano e aguarde a atualização dos ambientes. Se várias assinaturas mantêm o vínculo, trate todas.
3. Exclua o plano.

Tirar um plano da oferta de uma API impede novos pedidos dele, mas não encerra as assinaturas ativas.`,
        },
        {
          id: "portal",
          title: "Planos no Portal do Desenvolvedor",
          body: `O portal mostra o nome (ou o ID), a descrição e até três números de cada plano:

| No portal | Vem de |
|-----------|--------|
| Requisições por segundo | A parte inteira de \`limit-req.rate\`; sem ela, \`limit-count.count\` com \`time_window: 1\` |
| Cota diária | \`limit-count.count\` com \`time_window: 86400\` |
| Cota mensal | \`limit-count.count\` com uma janela de 28 a 31 dias, em segundos |

O portal indica “Limite de taxa não informado”, “Cota diária não informada” ou “Cota mensal não informada” quando falta o respectivo número. Uma taxa abaixo de uma requisição por segundo pode valer sem aparecer no cartão.`,
        },
        {
          id: "tamanho-configuracao",
          title: "Tamanho da Configuração de Planos",
          body: `A configuração de planos de um ambiente (recursos do gateway, planos, assinaturas e chaves de todas as APIs) tem um orçamento de **32 MiB** (33 554 432 bytes, inclusive). O limite vale para a configuração armazenada e para cada mensagem que um gateway recebe, medidas antes da compressão. Não há limite por número de chaves: conta o tamanho.

**Quando o orçamento é checado:** cada escrita que pode aumentar a configuração é medida ao ser confirmada, incluindo o crescimento já confirmado que ainda não chegou aos gateways. Isso vale para emissão e rotação de chaves, aprovação e reativação de assinaturas, publicação de planos, implantação com planos e escritas de configuração do gateway. Duas escritas concorrentes nunca usam a mesma folga.

**Quando a escrita é recusada:** a API responde \`409 Conflict\` com o código \`PLAN_SNAPSHOT_TOO_LARGE\` e nada muda. A revisão válida continua servida, nenhuma chave é entregue e nenhuma versão é consumida.

**Sempre permitidas:** revogar chaves, suspender ou encerrar assinaturas, remover recursos e qualquer recuperação. Essas operações nunca aumentam a configuração, nem mesmo acima do orçamento.

**Alerta:** o cartão de adesão de cada API mostra um aviso a partir de 80% do orçamento, com a utilização, o espaço livre e a medida mais próxima do limite. O mesmo dado está em \`plans_snapshot\` na adesão da API v1, e o backend registra no log cada mudança de nível (\`ok\`, \`warning\`, \`full\`).

**Se o limite for atingido:** libere espaço revogando chaves sem uso, encerrando assinaturas abandonadas ou removendo recursos que não servem mais, e repita a escrita. Se um ambiente ficar acima do orçamento (por exemplo, depois de uma restauração), o backend e o control plane tentam de novo com espera exponencial limitada a 1 minuto, por ambiente. Qualquer mudança relevante reavalia o ambiente na hora.`,
        },
        {
          id: "boas-praticas",
          title: "Boas Práticas",
          body: `**Nomenclatura:**
- Use IDs descritivos: \`plan-free\`, \`plan-pro\`, \`plan-enterprise\`
- Inclua os limites na descrição, que o portal exibe

**Limites:**
- Defina limites realistas para a capacidade do seu backend
- Use \`consumer_name\` como chave quando cada aplicação deve ter o seu limite
- Use \`limit-count\` para cotas por janela de tempo e \`limit-req\` para controle de taxa e burst
- Mantenha as políticas iguais em todos os ambientes, para que o portal mostre o que os desenvolvedores recebem

**Mudança de plano:**
- Revise os limites antes de mudar a chave de um plano em uso
- Confirme no console que as atualizações dos ambientes terminaram`,
        },
      ],
    },
  ],
}

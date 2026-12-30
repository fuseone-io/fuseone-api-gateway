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
        "Entenda como planos agrupam consumidores, em que ordem suas políticas valem e de quem um limite conta as requisições.",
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
          body: `O API Gateway aplica as políticas do plano depois que a autenticação da rota identifica a aplicação. Uma rota sem plugin de autenticação não identifica a aplicação, e o plano não vale nela.

**Quando o mesmo plugin está em vários lugares**, a configuração do consumidor prevalece sobre a do plano, e a do plano prevalece sobre a da rota. Por exemplo, um \`limit-count\` no plano substitui o \`limit-count\` da rota para os membros do plano.

Um membro que aponta para um plano inexistente recebe 503.`,
        },
        {
          id: "quem-conta",
          title: "De Quem um Limite Conta as Requisições",
          body: `Um limite conta as requisições pela **chave** (\`key\`) configurada no próprio plugin, e não pelo plano.

- \`remote_addr\` — o endereço IP do cliente. É o valor que o console sugere. Aplicações atrás do mesmo endereço dividem o mesmo limite.
- \`consumer_name\` — a aplicação autenticada. Cada membro do plano tem o seu contador.

O \`limit-req\` exige uma \`key\`. No \`limit-count\` com uma única janela, sem \`key\` vale \`remote_addr\`.

Com \`consumer_name\`, as requisições da mesma aplicação ainda somam entre as rotas que usam a mesma política do plano. Para cotas independentes por rota, configure o limite na rota, sem uma política do plano que a substitua.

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

> **Atenção:** Trocar a chave de um plano em uso muda de quem as requisições são contadas. Revise os limites existentes antes de alterá-los.`,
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
3. Preencha o **ID** e a **Descrição**
4. Adicione as políticas desejadas
5. Salve o plano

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
          body: `Uma aplicação entra num plano de duas formas:

- **À mão** — em **Aplicações**, edite a aplicação e escolha o **Plano**. Para tirá-la do plano, escolha **Sem plano**.
- **Por uma assinatura** — ao aprovar uma assinatura com plano, o backend aplica o plano à aplicação em cada ambiente onde a API está publicada. O plano vale para a aplicação inteira, em toda rota que a identifica. Um plano atribuído à mão é mantido: a assinatura não o substitui.

Uma mudança de plano ou de políticas vale quando o gateway recebe a nova configuração. O console mostra as atualizações pendentes, e o backend tenta de novo a cada minuto.`,
        },
        {
          id: "excluindo-plano",
          title: "Excluindo um Plano",
          body: `Um plano não pode ser excluído enquanto houver aplicações nele. O console mostra quantas aplicações pertencem ao plano e não oferece a exclusão nesse caso.

1. Mova para outro plano as aplicações que você atribuiu à mão.
2. Para as aplicações gerenciadas por assinaturas, altere essas assinaturas e espere o gateway refletir a mudança.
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

Os números ausentes aparecem como "não especificado". Uma taxa abaixo de uma requisição por segundo pode valer sem aparecer no cartão.`,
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

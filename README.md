# dwforum

Fórum minimalista para rodar como **serviço onion (Tor)**, feito para quase não precisar de manutenção.

- **Zero JavaScript**: funciona no Tor Browser no nível de segurança "Safest". A CSP bloqueia qualquer script.
- **Nenhuma requisição externa**: sem CDN, fontes ou analytics. Nenhum IP é registrado (atrás do Tor eles nem existem).
- **O container do fórum não tem rede** (`network_mode: none`). O Tor fala com ele por um socket Unix, então mesmo um bug no app não consegue vazar o IP do servidor.
- **Feito para a latência do Tor** (cada ida e volta custa ~0,85 s): uma requisição por página (o CSS vem dentro dela), HTML com gzip, conexões mantidas por 120 s e "voltar" sem rede. Detalhes e a configuração do Tor em [docs/tor.md](docs/tor.md).
- Binário Go único e estático + SQLite, numa imagem distroless (sem shell), somente leitura, sem capabilities.
- Contas sem e-mail, sessões com tokens com hash, CSRF em todos os formulários, bcrypt, intervalo mínimo entre posts e limite de cadastros. Os limites de login e cadastro valem por circuito Tor (o Tor informa o ID do circuito ao fórum), então um visitante não consegue bloquear o acesso dos outros. Cada conta aceita ainda 10 senhas erradas seguidas, depois uma por minuto; uma senha certa zera a contagem.
- Moderação: criar/apagar seções, apagar posts/tópicos, trancar tópicos, banir (com opção de apagar todo o conteúdo do usuário).

## Subir (no servidor)

Requisitos: Linux com Docker e o plugin Compose. Em Debian/Ubuntu, ative também as atualizações automáticas do sistema (`apt install unattended-upgrades`).

O repositório é privado, então o servidor usa uma chave só de leitura, que vale para este repositório e nada mais (*deploy key*). Crie a chave e cadastre a parte pública no GitHub antes de clonar:

```sh
sudo install -d -m 700 /root/.ssh
sudo ssh-keygen -t ed25519 -N '' -C dwforum-server -f /root/.ssh/dwforum_deploy
sudo cat /root/.ssh/dwforum_deploy.pub   # cole em Settings → Deploy keys → Add deploy key (sem "Allow write access")
```

Depois:

```sh
KEY='ssh -i /root/.ssh/dwforum_deploy -o IdentitiesOnly=yes'
sudo GIT_SSH_COMMAND="$KEY" git clone git@github.com:<seu-usuario>/dwforum.git /opt/dwforum
cd /opt/dwforum && sudo git config core.sshCommand "$KEY"   # o git pull das atualizações usa a mesma chave
sudo cp .env.example .env && sudo nano .env               # defina SUPERUSER e SUPERPASS (admin)
sudo docker compose up -d --build                           # constrói e sobe (alguns minutos na 1ª vez)
sudo docker compose logs tor | grep onion                      # seu endereço .onion

# Rebuild diário (backup + pacotes novos do Alpine/Tor + restart). Não fala com o GitHub.
sudo cp deploy/forum-update.service deploy/forum-update.timer /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now forum-update.timer
```

O endereço `.onion` é criado sozinho na primeira subida e aparece em destaque no log do Tor (`Forum online em: http://….onion`). Com `docker compose up --build` (sem `-d`) ele aparece direto no terminal. A chave fica no volume `tor-data`, então o endereço é o mesmo nas próximas subidas.

Pronto: o fórum já vem com a seção **Geral** e com o admin definido em `SUPERUSER`/`SUPERPASS`, criado na primeira subida. Se essa conta já existir, ela fica como está (a senha não é trocada pelo `.env`).

Sem `SUPERUSER`, crie o admin à mão: `sudo docker compose exec forum /forum -make-admin SEU_NOME` (mostra uma senha aleatória uma vez; se a conta já existe, só a promove a admin).

Pelo link **admin** no topo da página você:
- cria e apaga seções;
- vê os usuários e pode banir, desbanir, gerar uma nova senha (para quem esqueceu) ou apagar a conta com todos os posts;
- em cada tópico, apaga posts ou o tópico inteiro, tranca o tópico e bane o autor.

O timer diário faz um backup e reconstrói as imagens; às segundas, do zero, para pegar as correções de segurança dos pacotes do Alpine e do Tor. Ele **não** traz código novo nem imagens base novas: os Dockerfiles fixam as bases por digest, então o `--pull` não muda nada. Isso tudo chega só quando você aplica uma atualização testada (veja [Aplicar no servidor](#aplicar-no-servidor)).

## Atualizações automáticas (CI)

O código fica num repositório **privado no GitHub**, e o GitHub Actions faz os testes e a manutenção. O Dependabot atualiza as dependências sozinho, mas **nada chega na `main` sem passar por você**. Ele abre PRs para a branch `dev`; a `dev` inteira é testada; e só então sai um PR `dev → main` para você revisar. Nenhum servidor fala com o GitHub: aplicar uma atualização no servidor é sempre manual.

```
Dependabot (segunda, 05:00 UTC; alertas de segurança na hora)
   └─ PR para a dev (módulos Go, imagens Docker, actions, pip; versões com 7+ dias)
        └─ testes completos no PR (tests.yml)
             └─ passou: merge automático na dev (módulos Go e pip, minor/patch; dev-flow.yml)
                ou espera você (imagens Docker, actions, major)
                  └─ todo dia, 07:00 UTC (dev-flow.yml): testes completos na dev, se ela mudou
                     (às quintas, mesmo sem mudança: CVEs novos, pacotes novos do Alpine)
                       ├─ passou → abre/atualiza o PR dev → main  ← você revisa e faz o merge
                       └─ falhou → issue "Testes da branch dev falharam" (fecha sozinha quando volta a passar)

alerta de segurança → PR direto para a main (regra do GitHub) → testes → espera você
merge na main → testes → a main é trazida para a dev (PR main → dev, mesclado pela automação)
```

Por que os testes da `dev` rodam pelo agendamento diário, e não logo depois de cada merge: um merge feito pelo token do próprio GitHub Actions (o merge automático do Dependabot, a sincronização main → dev) não dispara workflows. O agendamento confere todo dia se a ponta da `dev` já foi testada.

Testes completos, os mesmos em todo PR, na `dev` e na `main` (`.github/workflows/tests.yml`):

- `check`: `scripts/check.sh` (URLs externas, arquivos proibidos no git, `shellcheck`, `gofmt`, `go vet`, `go test -race`, `golangci-lint` com `gosec`; o hook de pre-commit roda o mesmo script), depois `govulncheck` (vulnerabilidades conhecidas nos módulos Go e na biblioteca padrão que o código de fato chama) e os workflows e o `dependabot.yml` contra os seus schemas. Tudo num job só, porque cada job é cobrado por minuto inteiro;
- `gitleaks`: segredos nos commits novos de cada PR e push; no histórico inteiro no reteste da `dev`;
- `stack`: `scripts/stack-test.sh`, que constrói as duas imagens do zero, sobe a stack, confere que `forum` e `tor` ficam saudáveis, abre a página pelo socket e testa backup + restauração;
- `trivy (forum)` / `trivy (tor)`: vulnerabilidades HIGH/CRITICAL corrigíveis nas imagens que o `stack` construiu (nada vai para um registry).

O Go do CI é o mesmo da imagem `golang` do `Dockerfile`: o CI lê a versão de lá, então um PR só atualiza os dois.

### O quê / Quem atualiza / Quando

| O quê | Quem atualiza | Quando |
|---|---|---|
| Módulos Go (`go.mod`/`go.sum`, minor/patch, incluindo o `govulncheck`) | Dependabot, merge automático na dev | PR semanal "go-modules" (segunda), versões com 7+ dias |
| Imagens dos Dockerfiles (`golang`, `distroless`, `alpine`), e com elas o Go do CI | Dependabot (tag + digest), **você** faz o merge | PR semanal "docker-images" |
| Imagem `curl` do teste da stack | Dependabot, **você** faz o merge | PR semanal |
| Actions dos workflows (fixadas por SHA) | Dependabot, **você** faz o merge | PR semanal "actions": elas rodam com tokens que podem escrever, então alguém olha antes |
| `check-jsonschema` (lint da configuração) | Dependabot, merge automático na dev | PR semanal, 7+ dias |
| Updates major (qualquer um) | Dependabot abre, **você** decide | semanal |
| Alertas de vulnerabilidade | Dependabot abre o PR **para a main**, **você** faz o merge | na hora, sem esperar 7 dias |
| Pacotes do Alpine, incluindo o Tor (`apk upgrade`, sem versão fixa) | ninguém fixa: vêm a cada build do zero | reteste semanal da dev (com Trivy) e rebuild de segunda no servidor |

As imagens Docker não têm merge automático porque muitas vezes não há data de publicação confiável (o gcr.io não informa; um update só de digest não tem data), então a espera de 7 dias não é garantida.

### Configuração no GitHub (uma vez só)

Os passos 1 a 3 já estão aplicados neste repositório; ficam aqui para recriá-lo.

1. **Settings → Actions → General → Workflow permissions**: deixe *Read repository contents and packages permissions* e marque **Allow GitHub Actions to create and approve pull requests** (sem isso a automação não abre o PR `dev → main`).
2. **Settings → General → Pull Requests**: marque só **Allow merge commits** (desmarque squash e rebase: `dev` e `main` precisam do mesmo histórico), e deixe *Automatically delete head branches* desmarcado.
3. **Settings → Advanced Security** (ou *Code security*): ative **Dependency graph**, **Dependabot alerts** e **Dependabot security updates**. Os PRs normais de versão vêm do `.github/dependabot.yml`, não precisam de ativação.
4. **Proteção das branches.** No plano Free, um repositório privado não tem rulesets nem auto-merge. Por isso a automação nunca depende deles: um PR do Dependabot só entra na `dev` depois que os testes do commit mais novo dele passaram (job `merge-dependabot` do `dev-flow`), e o PR `dev → main` sempre espera você. O que fica sem trava técnica é o seu próprio `git push`: **nunca faça push direto na `main` nem na `dev`**, sempre por PR, e só faça o merge com os testes verdes. Se um dia assinar o GitHub Pro, crie em **Settings → Rules → Rulesets → New branch ruleset** um ruleset para cada branch (*Enforcement: Active*, sem *Bypass list*):
   - `main`: *Target* `main`; marque **Restrict deletions**, **Block force pushes**, **Require a pull request before merging** (0 aprovações: você é o único revisor) e **Require status checks to pass**, com os checks `check`, `gitleaks`, `stack`, `trivy (forum)` e `trivy (tor)`;
   - `dev`: *Target* `dev`; **Restrict deletions**, **Block force pushes** e **Require status checks to pass** com os mesmos checks.
   - Nos dois, deixe **desligado** *Require branches to be up to date before merging*: com ele, cada PR do Dependabot que entra na `dev` deixa os outros "desatualizados", e o Dependabot só refaz um PR quando há conflito, então os outros ficariam parados para sempre.
5. Um servidor instalado antes, quando o código ainda estava no GitLab, precisa trocar o remote uma vez (veja [Aplicar no servidor](#aplicar-no-servidor)).

A branch `dev` não precisa ser criada à mão: o workflow `dev-flow` a cria a partir da `main` no primeiro push na `main`.

Nada disso precisa de token criado à mão: os workflows usam o `GITHUB_TOKEN` de cada execução, com o mínimo de permissão por job. Os testes, que compilam código de terceiros, recebem só leitura; só a automação (`dev-flow.yml`, `dependabot-automerge.yml`) pode escrever, e ela roda sempre a cópia da `main` dos scripts, nunca a de um PR.

### Custo em minutos de CI

Repositório privado no plano gratuito: **2000 minutos por mês** de GitHub Actions (runners Linux). Cada job é arredondado para cima ao minuto inteiro. Acompanhe em *Settings → Billing and plans* da sua conta.

Estimativa por execução completa de testes (minutos somados de todos os jobs, que rodam em paralelo):

| Job | Minutos | Por quê |
|---|---|---|
| `stack` | 2–3 | build das duas imagens do zero, subir a stack e testar a restauração (sem dind, o Docker do runner é usado direto) |
| `check` | 2–3 | `go vet`, `go test -race`, `golangci-lint`, `govulncheck` e o lint da configuração; mais perto de 3 quando o `go.sum` muda e o cache esfria |
| `gitleaks` | 1 | um minuto, pelo arredondamento |
| `trivy (forum)` + `trivy (tor)` | 2 | baixa a base de vulnerabilidades |
| **Total** | **~7–9** | a primeira execução no GitHub (com `audit` e `lint-config` ainda separados) somou 9 |

Por mês, num mês típico:

| O quê | Execuções | Minutos |
|---|---|---|
| PRs do Dependabot (módulos Go, imagens, actions; às vezes pip, major, segurança) | ~14 | ~110 |
| Testes da `dev` (depois dos merges e o reteste de quinta) | ~8 | ~65 |
| Push na `main` (merge do PR `dev → main` e dos seus PRs) | ~4 | ~35 |
| `dev-flow` diário, relatórios, sincronização e merge automático | ~60 | ~60 |
| **Total** | | **~270**, mais os seus próprios PRs |

Cabe com folga nos 2000 minutos. Os testes de um PR que recebe um push novo são cancelados e recomeçados, então mesclar os PRs semanais em sequência não multiplica o custo.

### Aplicar no servidor

Depois de fazer o merge de um PR na `main`:

```sh
cd /opt/dwforum && sudo git pull && sudo deploy/update.sh
```

O `update.sh` faz o backup, reconstrói as imagens com as versões novas e só termina com sucesso quando os containers novos ficam saudáveis. Se a build falhar, o fórum antigo continua no ar. Se os containers novos não ficarem saudáveis, o comando falha. Para voltar à versão anterior: `sudo git checkout <commit anterior> && sudo deploy/update.sh`; depois, para voltar a seguir a `main`, use `sudo git checkout main`.

O servidor nunca fala com o GitHub sozinho (isso ligaria a conta ao IP do servidor nos registros do GitHub). O `git pull` manual é a única conexão, e só quando você decide.

**Servidor instalado quando o código estava no GitLab (uma vez só).** O repositório é privado, então o servidor precisa de uma chave só de leitura, que vale para este repositório e nada mais (*deploy key*):

```sh
sudo install -d -m 700 /root/.ssh
sudo ssh-keygen -t ed25519 -N '' -C dwforum-server -f /root/.ssh/dwforum_deploy
sudo cat /root/.ssh/dwforum_deploy.pub   # cole em Settings → Deploy keys → Add deploy key (sem "Allow write access")
cd /opt/dwforum
sudo git config core.sshCommand 'ssh -i /root/.ssh/dwforum_deploy -o IdentitiesOnly=yes'
sudo git remote set-url origin git@github.com:<seu-usuario>/dwforum.git
sudo git pull
```

## Backups: a única coisa que você precisa guardar

| Volume | Conteúdo | Se perder |
|---|---|---|
| `dwforum_tor-data` | **chave privada do .onion** | o endereço do fórum muda para sempre |
| `dwforum_forum-data` | banco de dados (`forum.db`) e `backup-1.db` … `backup-7.db` (uma cópia por dia da semana, feita pelo timer) | perde usuários e posts |

Copie os dois para fora do servidor de vez em quando (criptografados). As cópias diárias guardam os últimos 7 dias: protegem contra corrupção do banco e contra um erro de moderação percebido com atraso, mas não contra a perda do disco.

```sh
sudo docker run --rm -v dwforum_tor-data:/t -v dwforum_forum-data:/f -v "$PWD":/out alpine \
  sh -c 'tar czf /out/dwforum-backup.tgz /t /f/backup-*.db'
```

## Configuração (`.env`)

| Variável | Padrão | |
|---|---|---|
| `FORUM_TITLE` | `Fórum` | nome exibido |
| `FORUM_REGISTRATION_OPEN` | `true` | `false` fecha novos cadastros |
| `FORUM_POST_BURST` | `5` | posts seguidos permitidos por usuário antes do limite (admins não têm limite) |
| `FORUM_POST_COOLDOWN` | `15` | depois da rajada, segundos para liberar cada novo post |

## Desenvolvimento

Com Go instalado (versão do `go.mod`; com `GOTOOLCHAIN=auto`, o padrão, o `go` baixa a versão certa sozinho):

```sh
go test ./...
FORUM_DB=./dev.db FORUM_ADDR=:8080 go run .      # http://localhost:8080
FORUM_DB=./dev.db go run . -make-admin chefe    # admin local
git config core.hooksPath .githooks             # pre-commit: scripts/check.sh + gitleaks
scripts/check.sh                                # o mesmo do job `check` do CI
scripts/stack-test.sh                           # sobe a stack inteira num projeto à parte e testa (Docker)
```

`scripts/check.sh` faz as checagens rápidas: URLs externas, arquivos proibidos no git (`.env`, `*.db`, chaves do Tor, backups), `shellcheck`, `gofmt`, `go vet`, `go test -race` e, se instalado, `golangci-lint`. `scripts/stack-test.sh` constrói as duas imagens do zero, sobe a stack com volumes próprios (não toca no fórum que estiver rodando) e confere que os containers ficam saudáveis, que a página abre pelo socket e que um backup restaurado volta ao estado certo.

Sem Go instalado:

```sh
docker run --rm -v "$PWD":/src -w /src golang:1.27.5-alpine go test ./...
```

Um `forum.db` criado por qualquer versão anterior do fórum funciona sem migração: o esquema e as senhas (bcrypt) são os mesmos. As sessões abertas também continuam valendo.

## Cuidados operacionais

- Não rode outros serviços públicos (site normal, SSH com banner identificável etc.) no mesmo servidor sem pensar em correlação.
- O fórum mostra horários em UTC e não registra IPs nem user agents. Os logs do Docker guardam só erros do app e mensagens do Tor (rotacionados, máx. 10 MB).
- Se uma atualização deixar o fórum fora do ar, o timer falha: veja com `systemctl --failed` e `journalctl -u forum-update`.
- Se aparecer spam, feche os cadastros (`FORUM_REGISTRATION_OPEN=false`) ou aumente `FORUM_POST_COOLDOWN` / diminua `FORUM_POST_BURST`, e use "banir + apagar posts".

# dwforum

Fórum minimalista para rodar como **serviço onion (Tor)**, feito para quase não precisar de manutenção.

- **Zero JavaScript**: funciona no Tor Browser no nível de segurança "Safest". A CSP bloqueia qualquer script.
- **Nenhuma requisição externa**: sem CDN, fontes ou analytics. Nenhum IP é registrado (atrás do Tor eles nem existem).
- **O container do fórum não tem rede** (`network_mode: none`). O Tor fala com ele por um socket Unix, então mesmo um bug no app não consegue vazar o IP do servidor.
- Binário Rust único e estático + SQLite, numa imagem distroless (sem shell), somente leitura, sem capabilities.
- Contas sem e-mail, sessões com tokens com hash, CSRF em todos os formulários, bcrypt, intervalo mínimo entre posts e limite de cadastros. Os limites de login e cadastro valem por circuito Tor (o Tor informa o ID do circuito ao fórum), então um visitante não consegue bloquear o acesso dos outros. Cada conta aceita ainda 10 senhas erradas seguidas, depois uma por minuto; uma senha certa zera a contagem.
- Moderação: criar/apagar seções, apagar posts/tópicos, trancar tópicos, banir (com opção de apagar todo o conteúdo do usuário).

## Subir (no servidor)

Requisitos: Linux com Docker e o plugin Compose. Em Debian/Ubuntu, ative também as atualizações automáticas do sistema (`apt install unattended-upgrades`).

```sh
sudo git clone <url-deste-repo> /opt/dwforum && cd /opt/dwforum
sudo cp .env.example .env && sudo nano .env               # defina SUPERUSER e SUPERPASS (admin)
sudo docker compose up -d --build                           # constrói e sobe (alguns minutos na 1ª vez)
sudo docker compose logs tor | grep onion                      # seu endereço .onion

# Rebuild diário (backup + pacotes novos do Alpine/Tor + restart). Não fala com o GitLab.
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

O Renovate atualiza as dependências sozinho, mas **nada chega na `main` sem passar por você**. Ele abre MRs para a branch `dev`; a `dev` inteira é testada; e só então sai um MR `dev → main` para você revisar. Nenhum servidor fala com o GitLab: aplicar uma atualização no servidor é sempre manual.

```
Renovate (pipeline agendado diário, só roda o Renovate)
   └─ MR para a dev (semanal: crates, imagens, lockfile; na hora: alertas de segurança)
        └─ testes completos no MR
             └─ passou: merge automático na dev (crates minor/patch com 7+ dias)
                ou espera você (imagens Docker, major, segurança, cargo-audit, lockfile)
                  └─ pipeline da dev: testes completos de novo
                       ├─ passou → abre/atualiza o MR dev → main  ← você revisa e faz o merge
                       └─ falhou → issue "Testes da branch dev falharam" (fecha sozinha quando volta a passar)

merge na main → testes → a main é mesclada de volta na dev (fast-forward depois de um MR dev → main)
reteste semanal da dev (agendado), mesmo sem mudança: CVEs novos, pacotes novos do Alpine
```

Testes completos, os mesmos em todo MR, na `dev` e na `main` (`ci/tests.yml`):

- `check`: `scripts/check.sh` (URLs externas, arquivos proibidos no git, `shellcheck`, `cargo fmt`, `clippy -D warnings`, `cargo test`); o hook de pre-commit roda o mesmo script;
- `audit`: `cargo audit` (crates com vulnerabilidade conhecida);
- `gitleaks`: segredos no histórico inteiro do git;
- `lint:ci`: este CI contra o schema do GitLab;
- `stack`: `scripts/stack-test.sh`, que constrói as duas imagens do zero, sobe a stack, confere que `forum` e `tor` ficam saudáveis, abre a página pelo socket e testa backup + restauração;
- `trivy:forum` / `trivy:tor`: vulnerabilidades HIGH/CRITICAL corrigíveis nas imagens que o `stack` construiu (nada vai para o registry).

### O quê / Quem atualiza / Quando

| O quê | Quem atualiza | Quando |
|---|---|---|
| Crates (`Cargo.toml`, minor/patch) | Renovate, merge automático na dev | MR semanal (segunda), versões com 7+ dias |
| Crates transitivos (`Cargo.lock`) | Renovate (`lockFileMaintenance`), **você** faz o merge | MR semanal: o `cargo update` pode puxar versões com menos de 7 dias |
| Imagens dos Dockerfiles (`rust`, `distroless`, `alpine`) | Renovate (tag + digest), **você** faz o merge | MR semanal "docker images" (veja abaixo) |
| Imagens do CI (`docker`, `trivy`, `gitleaks`, `python`, `curl`, `renovate`) | Renovate (tag + digest), **você** faz o merge | no mesmo MR semanal "docker images" |
| Toolchain Rust (Dockerfile + CI juntos) | Renovate, MR próprio "rust toolchain", **você** faz o merge | quando sai uma versão |
| `cargo-audit` (versão + SHA256 no `ci/tests.yml`) | Renovate abre o MR; **você** calcula o hash (o comando vem no MR) | quando sai uma versão |
| `check-jsonschema` (lint do CI) | Renovate, merge automático na dev | MR semanal, 7+ dias |
| Updates major (qualquer um) | Renovate abre, **você** decide | quando sai |
| Alertas de vulnerabilidade | Renovate, **você** faz o merge | na hora, sem esperar 7 dias |
| Pacotes do Alpine, incluindo o Tor (`apk upgrade`, sem versão fixa) | ninguém fixa: vêm a cada build do zero | reteste semanal da dev (com Trivy) e rebuild de segunda no servidor |

Por que as imagens Docker não têm merge automático: o Renovate muitas vezes não sabe a data de publicação delas. O Docker Hub recusa listar mais de 1000 tags sem login (caso de `rust`, `python`, `docker` e `renovate`), o gcr.io não informa datas, e um update só de digest não tem data. Sem data, não dá para garantir os 7 dias; por isso elas vêm num MR semanal que espera você.

O `cargo-audit` é baixado já compilado e conferido por SHA256. O Renovate não sabe calcular o hash novo, e calcular no próprio CI não serviria para nada (o hash viria do mesmo download que ele deveria conferir). Por isso o MR dele não tem merge automático: o job `audit` falha até você colar o hash novo.

### Configuração no GitLab (uma vez só)

1. **Settings → Repository → Protected branches**: proteja `main` e `dev` (*Allowed to merge* e *Allowed to push*: Maintainers). Hoje a `main` não está protegida. Sem isso o token não chega aos jobs dessas branches, e qualquer pessoa com acesso de Developer poderia fazer push nelas.
2. **Settings → Access tokens**: o *Project access token* do Renovate (role **Maintainer**, escopos `api` e `write_repository`) serve para tudo. Se ainda não existe, crie.
3. **Settings → CI/CD → Variables**: a variável se chama **`AUTOMATION_TOKEN`** (se existir a antiga `RENOVATE_TOKEN`, apague-a e crie esta com o mesmo valor):
   - *Visibility*: **Masked** (ou *Masked and hidden*);
   - **Protect variable** marcado (só chega a `main` e `dev`);
   - **Environment scope: `automation`**. Só os jobs `renovate`, `dev:passed`, `dev:failed` e `sincronizar-dev` declaram esse environment; os jobs de teste, que compilam código de terceiros, não recebem o token.
4. Na mesma tela, **`GITHUB_COM_TOKEN`**: um token do GitHub sem nenhuma permissão (*fine-grained*, só repositórios públicos), Masked, Protected, environment scope `automation`. Sem ele o Renovate não consegue ver as versões do `cargo-audit` (ele pula essa dependência) e não traz changelogs.
5. **Settings → Merge requests**:
   - *Merge method*: **Merge commit**;
   - *Squash commits*: "Allow" ou "Do not allow" (nunca "Require");
   - marque **Pipelines must succeed**. É isso que impede o Renovate de fazer merge de algo quebrado na dev.
6. **Crie a branch `dev`** a partir da `main` (*Code → Branches → New branch*) e proteja-a (passo 1). O job `sincronizar-dev` também cria a branch se ela não existir, mas ela precisa existir para ser protegida.
7. **Build → Pipeline schedules**. Os agendamentos antigos `renovate` (`RENOVATE=true`) e `rebuild`, se existirem, devem ser **apagados**: o CI não usa mais `RENOVATE`. Crie (fuso **UTC**):

   | Descrição | Branch | Cron | Variável |
   |---|---|---|---|
   | `renovate` | `main` | `0 3 * * *` (diário, 03:00 UTC) | `TAREFA` = `renovate` |
   | `retestar-dev` | `dev` | `0 6 * * 4` (quinta, 06:00 UTC) | `TAREFA` = `retestar-dev` |

   O Renovate roda todo dia para os alertas de segurança saírem na hora; as atualizações normais só saem no run de segunda (`schedule` no `renovate.json`, antes das 06:00 UTC).

O CI usa `docker:dind` no job `stack`, que funciona nos runners compartilhados do GitLab.com. Em runner próprio, ele precisa de `privileged = true`.

### Custo em minutos de CI

O projeto é privado, então vale a cota do plano gratuito do GitLab.com: **400 minutos de compute por mês** nos runners compartilhados. Acompanhe em *Settings → Usage Quotas*.

Estimativa por pipeline de testes completo (minutos somados de todos os jobs, que rodam em paralelo):

| Job | Minutos | Por quê |
|---|---|---|
| `stack` | 10–13 | build release do Rust do zero com `lto = true` e `codegen-units = 1` (4,3 min medidos com 2 CPUs rápidas; o runner é mais lento), imagem do Tor, subir a stack e testar a restauração |
| `check` | 3–7 | `clippy` + `cargo test`; mais perto de 7 quando o `Cargo.lock` muda e o cache esfria |
| `audit`, `gitleaks`, `lint:ci` | ~2 | |
| `trivy:forum` + `trivy:tor` | ~2 | baixa a base de vulnerabilidades |
| **Total** | **~17–24** | a build release é mais da metade |

Por mês, num mês típico:

| O quê | Pipelines | Minutos |
|---|---|---|
| Renovate diário (só o job `renovate`) | 30 | ~60 |
| MRs do Renovate (crates, imagens, lockfile; às vezes toolchain, major, segurança) | ~14 | ~280 |
| Pipeline da `dev` depois de cada merge na dev | ~14 | ~280 |
| Reteste semanal da `dev` | 4 | ~80 |
| Merge do MR `dev → main` (pipeline da `main`; a sincronização seguinte é fast-forward sem pipeline) | ~4 | ~80 |
| Jobs de MR/issue/sincronização | ~25 | ~10 |
| **Total** | | **~790**, mais os seus próprios MRs |

**Isso passa da cota de 400 minutos.** Com a cota estourada, os pipelines param até o mês seguinte (ou até comprar minutos). Formas de caber, da mais eficaz para a menos:

- **Fazer o merge na dev de uma vez só:** os jobs de teste são `interruptible`, então um push novo na dev cancela o pipeline anterior que ainda está testando (*Settings → CI/CD → Auto-cancel redundant pipelines*, ligado por padrão). Se você mesclar os MRs semanais que esperam por você em sequência, só o último pipeline da dev roda até o fim. Corta até ~200 min.
- **Renovate semanal em vez de diário:** corta ~50 min, mas os alertas de segurança passam a esperar até 7 dias.
- **Comprar minutos** (pacote de 1000 minutos no GitLab.com) ou **usar um runner próprio** (não conta na cota; precisa de `privileged = true` para o dind).

### Aplicar no servidor

Depois de fazer o merge de um MR na `main`:

```sh
cd /opt/dwforum && sudo git pull && sudo deploy/update.sh
```

O `update.sh` faz o backup, reconstrói as imagens com as versões novas e só termina com sucesso quando os containers novos ficam saudáveis. Se a build falhar, o fórum antigo continua no ar. Se os containers novos não ficarem saudáveis, o comando falha. Para voltar à versão anterior: `sudo git checkout <commit anterior> && sudo deploy/update.sh`; depois, para voltar a seguir a `main`, use `sudo git checkout main`.

O servidor nunca fala com o GitLab sozinho (isso ligaria a conta do projeto ao IP do servidor nos registros do GitLab). O `git pull` manual é a única conexão, e só quando você decide.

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

Com Rust instalado ([rustup](https://rustup.rs)):

```sh
cargo test
FORUM_DB=./dev.db FORUM_ADDR=:8080 cargo run     # http://localhost:8080
FORUM_DB=./dev.db cargo run -- -make-admin chefe # admin local
git config core.hooksPath .githooks             # pre-commit: scripts/check.sh + gitleaks
scripts/check.sh                                # o mesmo do job `check` do CI
scripts/stack-test.sh                           # sobe a stack inteira num projeto à parte e testa (Docker)
```

`scripts/check.sh` faz as checagens rápidas: URLs externas, arquivos proibidos no git (`.env`, `*.db`, chaves do Tor, backups), `shellcheck`, `cargo fmt`, `clippy` e `cargo test`. `scripts/stack-test.sh` constrói as duas imagens do zero, sobe a stack com volumes próprios (não toca no fórum que estiver rodando) e confere que os containers ficam saudáveis, que a página abre pelo socket e que um backup restaurado volta ao estado certo.

Sem Rust instalado:

```sh
docker run --rm -v "$PWD":/src -w /src rust:1.100-alpine cargo test
```

Um `forum.db` criado pela versão antiga em Go funciona sem migração: o esquema e as senhas (bcrypt) são os mesmos.

## Cuidados operacionais

- Não rode outros serviços públicos (site normal, SSH com banner identificável etc.) no mesmo servidor sem pensar em correlação.
- O fórum mostra horários em UTC e não registra IPs nem user agents. Os logs do Docker guardam só erros do app e mensagens do Tor (rotacionados, máx. 10 MB).
- Se uma atualização deixar o fórum fora do ar, o timer falha: veja com `systemctl --failed` e `journalctl -u forum-update`.
- Se aparecer spam, feche os cadastros (`FORUM_REGISTRATION_OPEN=false`) ou aumente `FORUM_POST_COOLDOWN` / diminua `FORUM_POST_BURST`, e use "banir + apagar posts".

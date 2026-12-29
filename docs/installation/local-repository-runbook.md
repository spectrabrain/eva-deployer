# EVA Local Repository 설치 가이드

폐쇄망 대상 서버 한 대에 EVA를 설치하는 절차입니다. 인터넷 준비 서버에서 Bundle을 만들고,
대상 서버에서 **Tool 설치 → 설정 작성 → Local 준비 → 설치 → 결과 확인** 순서로 진행합니다.
`eva airgap prepare`와 `eva local prepare`가 포함된 Tool·Release를 사용합니다.
Main Harbor에서 자산을 받을 수 있는 환경은 [Remote 설치 가이드](remote-repository-runbook.md)를 따릅니다.

## 1. [Airgap Bundle 준비 서버] Tool 설치 및 Bundle 생성

폐쇄망 반입 전에 **인터넷에 연결된 별도 준비 서버**에서 `eva airgap prepare`로 Bundle을 만듭니다.
Base Release 압축을 풀고 포함된 installer로 EVA Tool을 설치한 뒤, 해당 Release로 준비합니다.

### 준비 서버 확인

| 항목 | 진행 조건 |
| --- | --- |
| OS·권한 | Ubuntu 24.04, `linux/amd64`, sudo 권한 |
| Tool·Release | 설치할 버전의 Base Release ZIP |
| Docker·AWS CLI | Docker daemon과 AWS CLI 설치 완료; `prepare`는 이 두 도구를 설치하지 않습니다. |
| 다운로드 접근 | 패키지·차트·Registry·모델·snapshot 경로와 AWS STS 접근, 이미지 ECR pull·모델 및 snapshot S3 list/read 권한 |
| OS 패키지 | Ubuntu·Docker·NVIDIA APT 저장소와 인덱스 준비, 대상 OS·kernel에 맞는 의존 패키지 |
| 공간 | Bundle 파일, 다운로드 캐시와 검증용 압축 해제를 수용할 디스크 공간; 사용자 홈과 임시 공간 모두 확인 |

`prepare`가 필요한 도구와 자산을 확인하며, 부족한 항목이 있으면 중단합니다.
Runtime 경로가 없거나 Tool 설치기가 만든 빈 폴더이면 준비 서버에 온라인으로 설치하므로
APT/pip 변경이 가능한 서버를 사용합니다. 기존 유효 Runtime은 재사용합니다.
내용이 있는 불완전한 Runtime은 보존하고 중단하므로 `sudo eva runtime validate`로 확인한 뒤 복구합니다.
`sudo eva airgap prepare`는 저장된 AWS 인증을 검증하고, 인증이 없거나 검증에 실패하면
AWS Access Key ID, AWS Secret Access Key와 Region을 입력받습니다. Secret은 화면에 표시하지
않으며, Region의 기본값은 `ap-northeast-2`입니다. 검증된 인증은
`/var/lib/eva/credentials/aws_key.ini`에 자동 저장해 다음 실행에서 재사용합니다.
비대화형 실행은 해당 파일을 미리 준비합니다.

### 준비 서버의 Tool 설치와 Release 검증

전달받은 `eva-base-release-*.zip` 하나를 사용자 홈에 둡니다.
기존 `eva-base-release` 폴더가 있다면 별도 보관한 뒤 새 폴더에 풉니다.

```bash
cd "$HOME"
unzip -q eva-base-release-*.zip -d eva-base-release
cd eva-base-release
sudo bash ./eva-tool-installer.sh
sudo eva verify
eva airgap prepare --help
```

installer는 Release를 검증하고 **Current Release**로 등록합니다. 이후 명령은 해당 Release를
자동으로 사용하므로 `--release`를 지정할 필요가 없습니다. 압축을 푼 폴더는 보존합니다.
Bundle 생성에는 **Base Release 원본**을 사용합니다.

### CUDA 대상 리비전 맞춤 준비 — 필요한 경우에만

**일반 `eva airgap prepare`에도 CUDA Toolkit 저장소가 자동으로 포함됩니다.**
아래 절차는 CUDA 파일을 빠뜨리지 않기 위한 필수 단계나 `eva local prepare` 이후의 추가 설치가
아닙니다. **표준 Bundle의 compiler 후보가 대상 서버의 기존 GCC·기반 라이브러리와 맞지 않을 때**
준비 서버에서 반입 후보를 대상에 맞춰 다시 선택하는 예외 절차입니다.

일반 준비는 준비 서버의 설치 상태와 분리된 빈 dpkg 상태로 의존성을 계산합니다. 따라서 CUDA
저장소를 포함했다는 사실만으로 모든 고객 서버의 기존 OS 패키지 리비전과 호환된다고 보장하지
않습니다. 예를 들어 Bundle의 `gcc-13`이 다른 리비전의 `cpp-13`을 정확히 요구하고 대상에는 기존
리비전이 설치돼 있으면, 설치기의 기존 버전 보존 정책 때문에 중단됩니다. GCC `.1/.2`는 이
Ubuntu 패키지 리비전 차이의 사례이지 GCC 언어 버전 13.1/13.2를 바꾸라는 뜻이 아닙니다.

| 대상 상태·증상 | 이 절차 필요 여부 | 진행 방법 |
| --- | --- | --- |
| 표준 Bundle의 CUDA 설치 계획이 신규 패키지만으로 통과 | 불필요 | 일반 Bundle로 진행; 아래 빌더를 별도 재실행하지 않음 |
| 실제 CUDA 12.8 `nvcc` 검증이 성공하고 설치기가 Toolkit을 재사용 | 불필요 | 기존 Toolkit 유지; `nvidia-smi`의 CUDA 표시만으로 판단하지 않음 |
| 대상의 전역 의존성은 정상이나 CUDA 계획이 GCC/CPP exact-version 충돌 또는 기존 기반 패키지 변경 필요로 중단 | 필요 | 대상 상태를 복사해 맞춤 계획 확인 후 새 Bundle 생성 |
| Python `.17/.18` 불일치 등으로 전역 APT 의존성이 이미 깨짐, 또는 dpkg 미완료 transaction 존재 | 이 절차로 해결하지 않음 | 9절의 별도 승인형 복구 후 다시 판단; 깨진 상태로 맞춤 Bundle을 강제 생성하지 않음 |
| OS·아키텍처·커널·드라이버 조건 자체가 다름 | 이 옵션만으로 해결하지 않음 | 해당 조건에 맞는 준비·복구 경로 확인; 기존 libc/systemd/드라이버 변경을 허용하는 옵션이 아님 |

필요한 경우에만 다음 순서로 진행합니다.

1. **대상 Airgap 서버**에서 현재 `/var/lib/dpkg/status`를 복사해 **인터넷 준비 서버**로 옮깁니다.
   준비 서버 자신의 상태 파일을 사용하지 않습니다. 이 파일은 의존성 계획 입력이며 OS/DB 백업이
   아닙니다. 수집 후 대상 패키지 상태가 바뀌었다면 다시 수집합니다.
2. 준비 서버의 해당 Release 스크립트로 `plan`을 실행합니다. `PROFILE`·`TARGET_KERNEL`은 다음
   절에서 선택하는 실제 대상 값으로 바꾸고, 상태 파일 경로는 준비 서버의 절대 경로를 씁니다.
3. 계획이 성공하면 **같은 대상 상태 변수를 전달해 `eva airgap prepare`로 새 Bundle을 생성**합니다.
   이 명령이 내부에서 빌더의 `download`를 호출하므로 따로 `download`를 한 번 더 실행하지 않습니다.
4. 최종 Bundle 검증·반입 후 대상에서 `eva local prepare`와 GPU/설치 검증을 진행합니다.
   여러 대상의 패키지 상태가 다르면 각각 호환성을 확인하며, 한 서버의 상태로 만든 Bundle을
   다른 상태의 서버에도 호환된다고 간주하지 않습니다.

```bash
# 인터넷 준비 서버에서 실행. 경로와 대상 profile/kernel을 실제 값으로 대체한다.
TARGET_STATUS=/absolute/path/target-dpkg-status
PROFILE=L40sx1
TARGET_KERNEL="<대상 서버의 uname -r>"

EVA_CUDA_TARGET_STATUS="$TARGET_STATUS" \
  bash scripts/download/build_cuda_toolkit_repo.sh plan

# plan 성공 후 최종 Bundle 생성. sudo 앞의 단발 환경변수는 보존되지 않을 수 있으므로 env 사용.
sudo env EVA_CUDA_TARGET_STATUS="$TARGET_STATUS" \
  eva airgap prepare --vllm-profile "$PROFILE" --target-kernel "$TARGET_KERNEL" --yes
```

이 환경변수 전달 지원이 포함된 **Tool·Base Release**를 사용해야 합니다. 기존 구형 Tool은 해당
변수를 다운로드 backend에 전달하지 않을 수 있습니다. 단독 `download`로 별도 저장소를 만든 뒤
변수 없이 일반 `prepare`를 실행하면 그 저장소가 최종 Bundle에 그대로 들어간다고 보장할 수 없습니다.
빌더의 단독 `download`는 저장소만 생성·검증하려는 개발/진단용이며 최종 Bundle 생성 명령이 아닙니다.

기본 GCC major는 Ubuntu24.04의 13이며 `EVA_CUDA_GCC_MAJOR`로 지정할 수 있습니다.
대상에는 선택한 major의 `gcc-<major>-base` 설치 리비전이 있어야 합니다. 없거나 여러 리비전으로
모호하면 자동으로 가정하지 않고 중단합니다. 이 옵션은 compiler 세대를 바꾸는 절차가 아닙니다.
compiler/development 후보는 대상의 설치된 `gcc-base` 리비전을 따릅니다. 해당 리비전이 현재
저장소에 없으면 `plan`이 실패합니다. 이때는 승인된 서명 snapshot sources를
`EVA_CUDA_UBUNTU_SOURCES`로 **plan과 prepare 양쪽에** 전달해야 하며, 상태 파일만으로 사라진
DEB가 복원되지는 않습니다. 기존 pin 제거·강제 업그레이드/다운그레이드로 통과시키지 않습니다.
고객사의 특정 GCC/Python 리비전을 제품에 고정하지 않습니다.

### Bundle 생성과 검증

Agent를 설치할 대상 서버의 **GPU profile과 정확한 커널(`uname -r`)을 확인**합니다.
준비 서버의 GPU·커널과는 무관합니다. `PRO6000-MIGx4`는 GPU 1장을 MIG 4개로 나눈 구성이며,
`PRO6000x1`은 MIG 없이 전체 GPU를 사용합니다.

| 대상 GPU | 물리 GPU 수 | MIG 구성 | `--vllm-profile` |
| --- | --- | --- | --- |
| NVIDIA RTX A6000 | 1장 | 사용 안 함 | `A6000x1` |
| NVIDIA L40S | 1장 | 사용 안 함 | `L40sx1` |
| NVIDIA L40S | 2장 | 사용 안 함 | `L40sx2` |
| NVIDIA RTX PRO 5000 Blackwell 72GB | 2장 | 사용 안 함 | `PRO5000-72GBx2` |
| NVIDIA RTX PRO 5000 Blackwell | 3장 | 사용 안 함 | `PRO5000x3` |
| NVIDIA RTX PRO 6000 Blackwell | 1장 | 4개 | `PRO6000-MIGx4` |
| NVIDIA RTX PRO 6000 Blackwell | 1장 | 사용 안 함 | `PRO6000x1` |

`L40sx2`와 `PRO5000-72GBx2`는 Agent Values 3.3.0 이상에서 지원합니다.
Agent의 `chartmuseum/release/3.3.0`에 게시된 Docker/Harbor Values를 그대로 사용합니다.

예를 들어 대상 서버가 L40S 1장이고 MIG를 사용하지 않으며, **대상에서 확인한** 커널이
`6.17.0-1025-oem`이면 다음과 같이 실행합니다. 커널 값은 예시이며 서버마다 확인합니다.

```bash
sudo eva airgap prepare --vllm-profile L40sx1 --target-kernel 6.17.0-1025-oem --yes
```

선택한 profile의 vLLM 이미지만 포함하므로 Agent 설치 시 대상의 GPU·MIG 구성도 표와 같아야 합니다.
다른 profile용 Bundle은 `--output`으로 다른 파일명을 지정해 준비합니다.
Agent를 설치하지 않는 경우에는 예시의 `L40sx1`을 사용해도 됩니다.

드라이버 옵션을 생략하면 **PRO5000/PRO6000 Blackwell은 `nvidia-driver-580-open`**,
그 외 profile은 `nvidia-driver-580`을 준비합니다. Blackwell은 이 준비 경로에서
`580-open`만 허용하며 다른 branch는 별도 검증이 필요합니다.
대상에서 `nvidia-smi`가 정상 동작하면 기존 드라이버를 유지합니다. 신규 오프라인 설치는
Bundle의 검증된 패키지·버전·대상 커널 metadata를 사용합니다.
준비 서버의 설치 상태·PPA와 분리된 공식 Ubuntu 저장소에서 **대상 커널 헤더·DKMS·빌드 도구와
전체 필수 의존 패키지**를 받으며 새 커널 이미지는 설치·반입 대상으로 선택하지 않습니다.
정확한 커널 헤더가 저장소에 없으면 준비 단계에서 중단합니다. 준비 서버의 커널로 대체하지 않습니다.

추가 옵션은 필요한 경우에만 지정합니다. 전체 옵션은 `eva airgap prepare --help`로 확인합니다.

| 옵션 | 생략 시 | 지정할 때 |
| --- | --- | --- |
| `--target-kernel UNAME_R` | **필수** | 대상 서버의 `uname -r` 결과. 준비 서버에서 명령 치환하지 않습니다. |
| `--driver-package PACKAGE` | Blackwell: `nvidia-driver-580-open`; 그 외: `nvidia-driver-580` | 선택 패키지 변경. `gpu_driver_package`를 따로 지정했다면 Bundle과 일치해야 합니다. |
| `--output FILE.tar.gz` | 사용자 홈의 기본 파일명 | 저장 위치를 바꾸거나 같은 Release의 다른 profile용 Bundle을 만들 때 |
| `--display-mode-selector FILE.zip` | 포함 안 함 | 대상 GPU의 Display Mode 전환에 필요한 NVIDIA 배포 ZIP을 반입할 때 |
| `--release PATH` | installer가 등록한 Current Release | 다른 Base Release로 준비할 때 |

Bundle에는 해당 Release의 설치 패키지·차트·이미지·모델·Qdrant snapshot과 Runtime,
Harbor 설치 파일, **실제 CUDA 12.8 Toolkit DEB 저장소**가 포함됩니다. CUDA keyring만 반입하지 않습니다.
실행 시 선택한 profile·드라이버 패키지·대상 커널과 저장 경로를 표시합니다.
Bundle은 `sudo`를 실행한 원래 사용자 홈에
`eva-airgap-bundle_<version>_<os>_<arch>.tar.gz`로 저장하며 해당 사용자가 복사할 수 있게
소유권을 맞춥니다. 기존 파일은 덮어쓰지 않습니다.
중단·실패하면 원인을 해결한 뒤 처음부터 다시 실행하고, 검증된 최종 Bundle만 반입합니다.

다운로드와 Docker 이미지 내보내기의 상세 출력은
`/var/log/eva/airgap-prepare/prepare-*/`의 비공개 로그에 저장합니다.
실패 메시지에 표시된 `inspect private log:` 경로를 `sudo tail -n 80 '<로그 경로>'`로 확인합니다.
로그는 실패 후에도 남으며 Bundle에 포함되지 않습니다. 인증 정보가 포함될 수 있으므로
공유할 때에는 필요한 오류 부분만 골라 인증 정보를 제거합니다.
상세 로그 경로를 출력하지 않는 기존 Tool은 이 기능을 제공하지 않습니다.

Docker의 containerd 기반 저장소에서 일부 단일 manifest가 `--platform linux/amd64` 내보내기를
거부할 수 있습니다. Tool은 요청된 이미지의 OS·아키텍처·manifest 형식을 확인한 뒤,
단일 manifest와 여러 플랫폼의 index를 따로 내보내 합칩니다. Index에는 플랫폼 선택을 유지하고,
합친 archive의 태그·설정·레이어를 검증합니다. 로컬에 남아 있는 다른 테스트 이미지는
자동으로 Bundle 대상에 추가하지 않습니다.
OCI 레이어는 비압축·gzip·zstd 형식을 지원하며, 압축된 blob의 digest와 압축을 푼 레이어의
`rootfs.diff_ids`를 각각 검증합니다.

Docker가 성공으로 종료해도 config·레이어가 빠져 있으면 해당 export를 사용하지 않습니다.
그룹 검증에 실패하면 각 이미지를 로컬에서 따로 내보내 검증하고, 정상인 이미지는 그대로
사용합니다. 개별 이미지도 검증에 실패한 경우에만 관리형 ORAS와 준비 단계의 비공개 registry
인증으로 **같은 image digest**의 원본 구성요소를 registry에서 직접 받습니다.
이 archive도 digest·태그·플랫폼·레이어 검증을 통과해야 사용하며, 복구에 실패하면 Bundle을
저장하지 않습니다. 로그의 `toomanyrequests`는 해당 Registry의 다운로드 제한을 뜻합니다.
실패 이미지의 출처와 복구 요청을 로그에서 확인한 뒤 해당 Registry의 제한·인증 상태를
해결하고 재시도합니다.

`prepare`는 Bundle을 검증한 뒤 최종 파일을 저장하고 위치·파일명·반입용 SHA-256을 표시합니다.
사용자가 `eva`, Release가 `3.3.0`인 경우 출력 예시는 다음과 같습니다.

```text
[OK] Airgap Bundle verified: /home/eva/eva-airgap-bundle_3.3.0_linux_amd64.tar.gz
[OK] Bundle SHA-256: <생성된-Bundle의-SHA256>
[OK] Bundle directory: /home/eva
[OK] Bundle filename: eva-airgap-bundle_3.3.0_linux_amd64.tar.gz
```

Bundle과 함께 Release 버전·GPU profile·드라이버 패키지·대상 OS/kernel 조건을 인계합니다.
출력된 SHA-256은 별도의 신뢰할 수 있는 경로로 전달해 대상 서버에서 비교합니다.
Release 버전에 `v`가 있으면 파일명에도 포함되므로 실제 출력 파일명을 사용합니다.
AWS 인증과 고객 설치 설정·TLS 개인 키는 Bundle에 포함하지 않습니다.

## 2. [공통] 준비 범위와 담당 구분

| 담당 | 작업 서버 | 완료할 작업 |
| --- | --- | --- |
| 준비 담당자 | Airgap Bundle 준비 서버 | 1절의 Bundle 생성·검증, 파일과 SHA-256 인계 |
| 설치 담당자 | Local 설치 서버 | 3~8절의 환경 확인·Tool 설치·설정·Local 준비·설치·결과 확인 |
| 운영 담당자 | Local 설치 서버 및 기존 Harbor 서버 | Harbor 주소와 기존 인증, 서비스 주소·인증서·라이선스·데이터 보존 조건 인계 |

### Airgap Bundle 파일 구조

`eva airgap prepare`가 생성하는 Bundle은 **Base Release와 오프라인 설치 자산**을 함께 포함합니다.
압축 내부 최상위 구조는 다음과 같습니다. `<version>`은 실제 Release 버전입니다.

```text
eva-airgap-bundle_<version>_linux_amd64.tar.gz
├── README.md
├── release.yaml                         # 버전·플랫폼·구성 파일·SHA-256
├── checksums.sha256                     # 파일별 무결성 검증
├── eva-tool-installer.sh                # Tool 설치 스크립트
├── eva-tool_<version>_linux_amd64.tar.gz # EVA CLI
├── eva-infra_<version>.tar.gz           # 인프라 설치 코드
├── eva-solution_<version>.tar.gz        # EVA 서비스 설치 코드
└── eva-offline_<version>_linux_amd64.tar.gz
                                        # Runtime·패키지·차트·이미지·모델
```

오프라인 자산 압축파일의 주요 구성은 다음과 같습니다. 세부 파일명·버전은 Release에 따라 달라집니다.

```text
runtime/                         # Ansible·Helm 등 관리형 실행 환경
out/cache/
├── airgap-preparation.yaml       # 선택한 GPU profile·드라이버 등 준비 정보
├── manifest.txt
├── apt/                         # OS 의존 패키지
├── docker/                      # Docker 설치 패키지
├── nvidia/                      # 드라이버·Container Toolkit
├── python-debs/                 # Python venv 관련 패키지
├── wheels/                      # Python 패키지
├── aws/ · cuda/ · helm/          # 설치 도구·바이너리
├── k3s/ · k8s/ · nfs/ · tools/
├── eva-app/ · eva-iam/           # 컴포넌트별 차트·Values 등
├── eva-dock/                     # EVA-Dock 차트
├── eva-agent/ · eva-vision/ · qdrant/
├── images/
│   ├── eva-images.tar            # 제품·보조 서비스·인프라 이미지
│   ├── k3s-images.tar
│   └── airgap-images.txt
├── models/                      # Agent 모델
├── vision-models/               # Vision 모델
├── qdrant-snapshots/             # Qdrant 초기 데이터
├── harbor/                      # Harbor 설치 파일
└── display_mode_selector/        # 옵션으로 지정한 추가 자산
```

vLLM 이미지는 1절에서 선택한 GPU profile 기준으로 포함됩니다. AWS 인증·고객 설치 설정·TLS 개인 키와
기존 운영 데이터·DB 백업은 포함하지 않습니다. 캐시와 Runtime은 6절의 `eva local prepare`가 자동 배치하므로
내부 압축파일을 수동으로 풀거나 파일을 따로 옮길 필요가 없습니다.

## 3. [Local 설치 서버] 설치 전 확인

| 항목 | 진행 조건 |
| --- | --- |
| 서버 | Ubuntu 24.04, `linux/amd64`, 설치 계정과 sudo 권한, 충분한 디스크·메모리 |
| 작업 승인 | Docker·k3s·GPU 실행 환경·영구 저장소 변경과 서비스 재시작이 가능한 시간 확보, 기존 데이터 백업 |
| Bundle | 준비 담당자가 전달한 파일·SHA-256·GPU profile·드라이버 패키지 확인 |
| Harbor | 사용할 실제 IP/DNS:port와 project 확인; 다른 서버의 Harbor를 사용하면 실행 중이어야 함 |
| GPU | Agent/Vision 설치 시 지원 GPU 확인, Agent는 Bundle과 동일한 GPU·MIG 구성 필요 |
| 커널·패키지 | 드라이버 신규 설치 시 `uname -r`가 Bundle 준비값과 일치; `sudo apt-get --simulate check` 성공, `sudo dpkg --audit` 출력 없음 |
| Secure Boot | 신규 DKMS 설치는 비활성 상태 확인 필요; 활성/미확인은 승인된 서명·MOK 절차 결정 후 진행 |
| 서비스 | App/IAM 접속 주소, DNS·방화벽, TLS 인증서, 발급된 라이선스; 외부 IAM이면 SSO·Redis 연결값 |
| 데이터 | 영구 저장소 경로·용량·권한, 기존 데이터 백업 |

`nvidia-smi`가 정상인 기존 드라이버는 별도 보존 옵션 없이 재사용합니다. 이 경우 Bundle의
드라이버 대상 커널에 맞추려고 서버 커널·드라이버를 변경하지 않습니다.
CUDA 12.8은 `/usr/local/cuda-12.8/bin/nvcc --version`의 실제 버전으로 확인하고,
없으면 Bundle의 CUDA 저장소에서 설치한 뒤 다시 검증합니다. `nvidia-smi`의 CUDA 표시는
드라이버 지원 버전이며 Toolkit 설치 여부를 뜻하지 않습니다.
CUDA 신규 설치 공간은 `/usr/local` 20GiB와 `/var/tmp` 6GiB가 필요하며,
같은 파일시스템이면 합계 26GiB 이상의 여유 공간이 필요합니다.

### Harbor 주소 입력

설치 설정의 `repository.registry`에는 **대상 서버에서 접근 가능한 실제 Harbor IP/DNS:port**를
입력합니다. `http://`·`https://` 같은 URL scheme은 넣지 않습니다.

| Harbor 구성 | 입력할 주소 |
| --- | --- |
| 대상 서버에 새로 설치 | 대상 서버 IP/DNS와 `32080`. 예: `192.0.2.20:32080` |
| 기존 또는 다른 서버의 Harbor 사용 | 해당 Harbor의 실제 IP/DNS:port. node와 Pod에서 모두 접근 가능해야 합니다. |

### 설치 구성·데이터 확인

- Agent의 Vision 기능을 사용하려면 설치 구성에서 Vision도 선택합니다.
- 기존 Harbor를 사용하면 이미지·모델을 게시할 권한이 있는 인증을 준비합니다.
- Local 설정에는 `credentials.aws`를 넣지 않으며, 대상 서버에 AWS credential을 반입하지 않습니다.
- 재시도·업그레이드 시 기존 모델 캐시와 Qdrant 데이터의 **PV/PVC를 삭제하지 않습니다.**
- 드라이버·Toolkit·CUDA 설치가 기존 GCC/systemd 정합성 오류나 기반 패키지 변경 필요로 중단되면
  강제 설치하지 않습니다. 이전 서버 전용 downgrade 복구물을 새 서버에 적용하지 않습니다.

## 4. [Local 설치 서버] Bundle 반입·Tool 설치

준비한 Bundle을 대상 서버의 사용자 홈에 복사합니다. `<version>`은 준비 완료 시 출력된
파일명의 버전으로 바꿉니다. 처음에는 EVA Tool이 없으므로 반입 파일 확인과 압축 해제만 OS 명령으로 진행합니다.

```bash
cd "$HOME"
sha256sum 'eva-airgap-bundle_<version>_linux_amd64.tar.gz'
```

출력값이 준비 서버에서 기록한 SHA-256과 일치하면 Tool을 설치합니다.

```bash
(
  set -e
  cd "$HOME"
  mkdir eva-base-release
  tar -xzf 'eva-airgap-bundle_<version>_linux_amd64.tar.gz' \
    -C eva-base-release --no-same-owner --keep-old-files
  cd eva-base-release
  sudo bash ./eva-tool-installer.sh
  sudo eva verify
  eva local prepare --help
)
```

installer가 이 폴더를 Current Release로 등록하므로 설치 후에도 보존합니다.
기존 폴더가 있거나 압축 해제에 실패하면 내용을 확인·보관한 뒤 새 폴더에 다시 풉니다.
이후 5절에서 설정을 작성하고, 6절의 `eva local prepare`로 캐시·Runtime·Harbor를 준비합니다.
캐시 경로나 helper를 직접 지정할 필요는 없습니다.

## 5. [Local 설치 서버] 단일 설치 설정 작성

대상 서버의 **일반 계정**으로 실행합니다. 기본 결과는 사용자 홈의
`eva-install.yaml`이며 새 파일만 권한 `0600`으로 생성합니다.

```bash
eva install configure
```

1. 설치환경 **local**을 선택합니다.
2. **Infra-only / Infra + Solution**을 선택합니다.
3. Solution이면 HTTP/HTTPS, 동일 주소·별도 도메인·IP 직접 접속을 선택합니다.
4. IAM+App 함께 설치 또는 App+외부 IAM을 선택하고, 필요한 Agent/Vision을 고릅니다.
5. 생성 파일을 열어 남은 필수 입력과 고객사 설정을 채웁니다.

기존 설정 파일이 있으면 내용을 확인해 사용하거나 `--output FILE`로 새 파일을 생성합니다.
Local은 현재 서버에 설치하므로 `targets`에는 `ansible_connection: local`인 대상 하나를 둡니다.

| 설정 | 입력할 내용 |
| --- | --- |
| `site.id` | 고객사·설치 환경의 고유 Site ID |
| `repository` | `mode: local`, 실제 내부 Harbor의 `registry`, 승인된 `project` |
| `targets.server-a.ansible` | 대상 사용자, local 접속·sudo 정보 |
| `targets.server-a.values.iam` | 함께 설치할 IAM의 주소·관리자 설정·TLS·Redis |
| `targets.server-a.values.app` | App 공개 주소·TLS·라이선스, 외부 IAM 사용 시 SSO·Redis 연결값 |
| `targets.server-a.values.agent` / `targets.server-a.values.vision` | 기본값을 변경할 때만 추가 |

`<...>` 필수 입력은 모두 실제 값으로 바꿉니다. 대상의 인증서·데이터 경로는 절대 경로로 씁니다.
App/IAM만 설치할 때는 `components.agent`·`components.vision`을 선택하지 않습니다.
Values는 생성된 `targets.server-a.values.<component>` 아래에 작성합니다.

### 기본으로 처리되는 설정

기본 Local 설치에서는 아래 항목을 설치 YAML에 추가할 필요가 없습니다.

| 항목 | 기본 동작 |
| --- | --- |
| Harbor 계정 | 새 Harbor는 Deployer 기본 계정으로 준비하며, 기존 Harbor는 저장된 인증을 재사용합니다. `eva local prepare`가 k3s 인증도 구성합니다. |
| Qdrant snapshot | Local 모드에서는 `harbor` 방식과 `values-k3s.harbor.yaml`을 자동 선택합니다. |
| Agent vLLM profile | 설치 시 실제 GPU·MIG 구성으로 자동 결정합니다. 대상 구성이 Bundle 준비 시 선택한 profile과 같아야 합니다. |

기존 Harbor의 인증을 사용할 수 없을 때만 `eva local prepare`가 계정을 숨김 입력으로 받습니다.
비대화형 실행에서 인증을 지정해야 하면 `targets.server-a.ansible`의
`harbor_admin_user`·`harbor_admin_password`에 지정합니다.
`k3s_dockerhub_mirror_enabled: true`는 Docker Hub 주소를 그대로 참조하는 구형·custom 차트가
필요한 경우에만 사용하며, 기본 3.3.0 차트 설치에는 지정하지 않습니다.

전체 schema와 자동화용 샘플 옵션은 [단일 설치 설정](single-file-configuration.md)을 참고합니다.
설정과 비밀번호를 Git·Release·Bundle·채팅에 넣지 않습니다.

### 주소·TLS·IAM·라이선스

- **HTTPS 권장:** hostPath 인증서를 사용할 때 대상의 `ingress.tls.hostPath` 디렉터리에 PEM 형식의
  `tls.crt`와 `tls.key`를 준비합니다. 인증서 SAN은 실제 접속 DNS/IP와 일치해야 합니다.
  개인 키는 제한된 권한으로 관리합니다. 기존 TLS Secret 방식은 승인된 Secret을 먼저 준비합니다.
- **HTTP:** 격리된 테스트에만 사용합니다. wizard가 생성한 HTTP 설정을 사용하며 TLS 생성 여부만
  꺼서 전환하지 않습니다. Repository 모드와 TLS 설정은 별개입니다.
- **동일 주소:** App은 `/`, IAM은 `/iam`을 사용합니다. 비표준 외부 포트는 실제 Ingress/LB 노출,
  App 주소, IAM 공개 URL과 client redirect URI를 함께 맞춥니다.
- **IAM 함께 설치:** 같은 target의 SSO URL·client Secret은 Deployer가 자동 전달합니다.
  Secret을 터미널에 출력하거나 App 명령행으로 복사하지 않습니다.
- **외부 IAM:** App의 SSO URL·realm·client·관리 API Secret·Redis 연결값을 입력합니다.
  App Pod에서도 IAM/Redis에 접근할 수 있어야 하며, 외부 IAM의 App redirect URI·권한은 별도로
  승인·구성합니다. Deployer가 외부 IAM을 변경하지는 않습니다.
- **라이선스:** Local 기본 활성화 방식은 `offline`입니다. 발급된 제품 코드·API key·shared key와
  방식을 맞춥니다. `online` 라이선스를 의도적으로 사용한다면 App의 라이선스 서버 접근이 필요합니다.
  차트 공개 기본 비밀번호는 운영 정책에 맞게 변경하고 IAM Redis와 App 연결값도 함께 맞춥니다.

## 6. [Local 설치 서버] Local 준비와 사전 조건 확인

### Local 자산 준비

```bash
sudo eva workspace validate --config "$HOME/eva-install.yaml"
```

설정 검증이 성공하면 같은 설정 파일로 Local 설치 자산과 Harbor를 준비합니다.

```bash
sudo eva local prepare --config "$HOME/eva-install.yaml" --yes
```

이 명령은 Current Release의 캐시·Runtime을 자동 배치하고 필요한 Docker·Harbor를 준비한 뒤,
Bundle의 이미지를 적재·게시합니다. Agent를 선택하면 Qdrant snapshot도 게시합니다.
Vision 모델은 이후 `eva install`의 Vision 단계에서 게시하고 서비스 캐시에 배치합니다.
기존 Harbor의 설정과 데이터를 재사용하며, 필요한 자산은 Bundle에서 가져옵니다.

Docker 신규 설치는 Bundle의 로컬 저장소에서 필요한 패키지만 선택하고 기존 설치 버전을
보존합니다. 설치 전후 전체 APT 의존성과 dpkg 상태를 검사하며, libc·systemd·커널·GPU 등
기반 패키지 변경이 필요하면 강제 설치하지 않고 중단합니다. 이 경우 대상에 맞는 의존
패키지를 준비한 뒤 다시 실행합니다. 캐시의 모든 DEB를 수동 일괄 설치하지 않습니다.

Base/NFS, Python venv와 NVIDIA Container Toolkit도 같은 신규 패키지 전용 로컬 APT 계획을
사용합니다. 기존 설치 버전은 정확히 pin하며 업그레이드·다운그레이드·삭제·무관한 configure를
허용하지 않습니다. 전역 의존성이 이미 깨진 서버는 **변경 전에 중단**합니다.
Toolkit 단계에서 발견된 Python 불일치만으로 그 단계가 원인이라고 단정하지 않습니다.

### 반입 패키지 불일치로 중단됐을 때

Python 다운로드는 인터넷 준비 서버에서 자동 수행되며, 준비 서버의 설치 상태와 분리된 빈
dpkg 상태로 전체 의존성을 계획합니다. 대상에서 별도 다운로드 단계로 실행하지 않습니다.
필수 후보 누락이나 인증된 APT 메타데이터의 SHA256·크기 불일치가 있으면 완료하지 않습니다.
Python 다운로드 스크립트를 단독 진단할 때 승인된 snapshot sources는 `EVA_PYTHON_APT_SOURCES`로
지정할 수 있습니다. 이 스크립트의 단독 출력만으로 최종 Bundle이 갱신되는 것은 아닙니다.
기존 출력에 다른 리비전의 DEB가 남아 있으면 새 `OUT_DIR`로 준비합니다. 기존 Bundle을 삭제하지 않습니다.

CUDA/GCC 후보 충돌은 1절의 **CUDA 대상 리비전 맞춤 준비** 적용 조건을 확인하고 인터넷 준비
서버에서 새 Bundle을 만듭니다. 모든 설치 서버에서 필수로 수행하는 후속 단계가 아닙니다.
CUDA 설치에서도 compiler family 후보를 대상 리비전에 pin합니다. 신규 `libc6-dev`·`libc-dev-bin`은
허용하지만 기존 libc runtime이나 이미 설치된 개발 패키지의 버전 변경은 허용하지 않습니다.

### Local 준비 완료 확인

Runtime 경로가 없거나 빈 디렉터리이면 Bundle로 자동 구성합니다. 비어 있지 않은 Runtime이
유효하지 않으면 기존 내용을 보존하고 중단하므로, 내용을 삭제하지 말고 검증 오류를 확인합니다.

HTTP Harbor 주소를 Docker 전송 설정에 추가할 때는 Docker가 재시작될 수 있으므로 승인된
작업 시간에 실행합니다. 같은 서버의 기존 Compose Harbor에서 로컬 syslog `1514` 연결 오류로
기동에 실패한 컨테이너는 로그 수집기 연결을 확인한 뒤 기존 컨테이너만 자동으로 시작합니다.
재생성·재설치하지 않으며, 의도적으로 중지한 컨테이너·다른 서버의 Harbor·k3s Harbor는
이 자동복구 대상이 아닙니다. 대상이나 오류를 안전하게 식별하지 못하면 변경하지 않고 중단합니다.

`[OK] Local preparation completed`를 확인한 뒤 설치를 진행합니다.
캐시 파일의 checksum은 처음 풀 때 한 번 검증합니다. 재실행이나 `eva preflight gpu`·`eva install`은
같은 Bundle의 캐시를 파일 목록·크기만 확인하고 다시 해싱하지 않고 재사용합니다. 다른 Bundle의 캐시나
파일이 빠지거나 크기가 바뀐 캐시는 덮어쓰지 않으므로 오류 내용을 확인하고 조치합니다.
외부 IAM·Redis 접근, GPU, 인증서의 실제 유효성은 대상 환경에서 확인합니다.

### GPU preflight

Agent/Vision을 선택하면 `eva install`이 GPU 상태를 확인하고 필요한 구성을 적용합니다.
RTX PRO 6000 1장은 `eva install configure`에서 MIG 사용 여부를 선택합니다.
`targets.<target>.ansible.eva_gpu_mig_enabled: false`이면 전체 GPU를 재사용하고,
`true`이면 `PRO6000-MIGx4`에 맞춰 MIG 4개를 구성합니다. 같은 종류의 `1g.24gb` 4개가 이미 있으면
프로파일 ID와 관계없이 재사용하고, 재부팅 후에도 같은 ID로 복원합니다.
`A6000x1`, `L40sx1`, `L40sx2`, `PRO5000-72GBx2`, `PRO5000x3`에는 MIG를 적용하지 않습니다.
Agent는 1절에서 준비한 Bundle profile과 대상 구성이 같아야 합니다.

설치 전에 GPU preflight만 실행하려면 `eva local prepare`를 완료한 뒤 **Local 설치 서버에서** 실행합니다.

```bash
sudo eva preflight gpu
```

현재 서버의 GPU를 확인·준비하며 설치 설정 파일은 읽지 않습니다.
설정 파일에 지정된 Agent/Vision 타겟을 준비할 때는 `--config FILE`을 명시합니다. 추가 실행 확인은 필요하지 않습니다.

필요한 드라이버와 GPU/MIG를 준비하며 제품은 설치하지 않습니다. k3s가 아직 없으면 GPU preflight를
마친 뒤 일반 설치에서 Kubernetes 자원 노출을 확인합니다. 다른 MIG 분할이 있거나 변경할 GPU에
workload가 실행 중이면 중단하므로 해당 구성을 정리한 뒤 다시 실행합니다.
재부팅 안내가 나오면 **해당 설치 서버를 재부팅하고 같은 명령을 다시 실행**합니다.
Display Mode 전환이 필요한 RTX PRO 6000은 Bundle 준비 시 `--display-mode-selector FILE.zip`을 포함합니다.

### 기존 Argo CD 관리 연결 확인

기존 Argo CD가 관리하던 Local 설치 서버라면 연결 해제를 먼저 확인합니다. Git 등록 변경에는 별도 승인이
필요하며 `--yes`로 우회할 수 없습니다. 필요한 관리 서버 접근이 없으면 먼저 운영 담당자와 조치합니다.

```bash
sudo eva preflight argocd --config "$HOME/eva-install.yaml"
```

## 7. [Local 설치 서버] EVA 설치

준비가 완료된 Current Release로 설치합니다.

```bash
sudo eva install --config "$HOME/eva-install.yaml" --yes
```

캐시·Runtime·Harbor는 앞의 `eva local prepare`에서 준비한 구성을 사용합니다.
Release를 바꾸면 새 Bundle의 Tool 설치·검증부터 진행하고 `eva local prepare`를 다시 실행합니다.

선택한 component에 따라 precondition → Infra → GPU preflight → Config → IAM → Agent → Vision → App 순으로
실행합니다. GPU preflight는 Agent/Vision을 선택한 대상에 자동 포함됩니다.
Agent/Vision/App을 선택하면 Config가 자동 포함되며, n8n을 선택하면 마지막에 설치합니다.
Workspace와 component별 Values는 내부에서 생성합니다.
IAM/App 재설치 시 workload 재시작에 따른 일시 중단이 발생할 수 있습니다.

Agent 재설치 시 기존 Deployment를 0개로 축소하고 종료를 기다립니다. 소유 관계가 확인된
`Succeeded` Pod는 자동 정리하므로 필요한 Pod 로그는 재설치 전에 보관합니다.
실행 중·삭제 중이거나 finalizer가 있는 Pod를 강제 삭제하지 않으며 PVC·PV는 삭제하지 않습니다.
종료 대기나 안전정리에 실패하면 남은 Pod와 관리 주체를 확인하고, 대기를 건너뛰지 않습니다.

## 8. [Local 설치 서버] 결과 확인과 인계

설치 성공 시와 `eva check`의 `Access URLs`에서 설치한 App/IAM과 Local Harbor 접속 주소를 확인합니다.
n8n을 설치했다면 n8n 주소도 표시됩니다. 각 주소에는 설정한 HTTP/HTTPS, 공개 포트와 경로가 반영됩니다.

```bash
sudo eva status
sudo eva check --verbose
sudo eva inspect operations
sudo eva inspect logs --tail 200
```

완료 조건은 명령 종료뿐 아니라 다음 서비스 검증까지 포함합니다.

- 설정한 App 주소로 접속하고 새 브라우저 세션에서 로그인·로그아웃 확인
- IAM/Redis 연결과 발급된 라이선스의 활성 상태 확인
- 선택한 Agent/Vision의 GPU 할당과 실제 카메라·분석 요청 확인
- Vision 모델 다운로드·준비 완료와 모델 PVC 재사용 확인
- Qdrant snapshot 사용 시 대상 collection·복원 데이터 확인
- 데이터 저장·조회, 영구 저장소와 재기동 후 보존 확인

설치 Site·Release·Operation ID, 서비스 주소와 검증 결과를 운영 담당자에게 인계합니다.
`inspect values`와 `inspect config`는 **Secret을 마스킹하지 않고 출력**하므로 일반 로그 수집이나
채팅 공유에 사용하지 않습니다. 상세 조회는 [EVA Tool 명령어 가이드](../operations/eva-cli-command-guide.md)를 따릅니다.

## 9. [Local 설치 서버] 실패 처리와 변경 설치

| 상황 | 다음 조치 |
| --- | --- |
| `local prepare` 실패 | 터미널의 실패 단계와 원인을 확인하고 같은 준비 명령 재실행; 기존 캐시 파일 누락·크기 불일치 오류는 준비 담당자가 확인 |
| cache·Chart·모델 누락 또는 OS 패키지 불일치 | 준비 담당자가 대상 환경에 맞는 Bundle을 다시 준비·검증 |
| 재부팅 후에도 NVIDIA Driver/library version mismatch 발생 | 로드된 모듈·디스크 모듈·설치된 사용자 라이브러리 버전을 비교하고 설치 이력을 확인; 일반형 드라이버 강제 설치 금지 |
| image pull 실패 | Harbor 주소·인증·적재 태그와 node/Pod 접근 확인 |
| Vision 모델 준비 실패 | 캐시 무결성·모델 선택, Harbor 접근·게시 권한과 Vision 단계 로그 확인 |
| Qdrant artifact 조회 실패 | `local prepare`의 snapshot 게시 결과와 tag·인증 확인 |
| IAM Secret 조회 실패 | IAM 단계 로그와 기동·관리자 인증·realm/client 구성 확인 |
| 인증서·로그인·Redis 오류 | 실제 공개 URL·SAN·redirect URI·Redis endpoint/TLS·방화벽 정합성 확인 |
| 원본 설정 또는 Release 변경 | 설정 변경은 새 `install --config` 실행; Release 변경은 Bundle 검증·`local prepare`부터 진행 |

설치 실패는 해당 Operation의 상태·로그에서 확인합니다. `local prepare`에는 설치 Operation이
생성되지 않으므로 준비 실패는 터미널 출력으로 확인합니다.
설치 입력을 바꾸지 않고 외부 원인만 해결했다면 해당 Operation을 재시도합니다.

```bash
operation_id="<operation-id>"
sudo eva status "$operation_id"
sudo eva inspect logs --operation "$operation_id" --tail 200
sudo eva retry --yes "$operation_id"
```

`retry`는 원래 설정 snapshot과 Release로 설치 단계를 다시 실행합니다.
설정 수정이나 새 Release 적용은 `eva install --config`로 새 설치 작업을 시작합니다.

**일반 재설치·upgrade에서 DB, PVC, hostPath나 라이선스 데이터를 삭제하지 않습니다.**
데이터 초기화·DB 변경은 설치 재시도와 별개이며, 백업·복구 계획과 명시 승인이 필요합니다.
관련 작업은 [App DB 이전과 사용자 백업](../operations/app-database-migration.md),
[Helm 사용자 Values 백업](../operations/helm-user-values-backup.md)을 따릅니다.

### 이미 깨진 OS 의존성의 승인형 복구

일반 설치는 복구를 자동 수행하지 않습니다. `dpkg --audit`가 비어 있는 설치 완료 상태에서
특정 패키지 리비전 불일치를 복구하려면 백업·작업 시간·변경 대상을 먼저 승인받습니다.
다음 명령의 패키지와 버전은 현장 진단으로 결정한 값으로 대체합니다.

```bash
sudo bash scripts/install/repair_offline_debs.sh plan /absolute/path/repair-debs PACKAGE=VERSION
sudo bash scripts/install/repair_offline_debs.sh install /absolute/path/repair-debs PACKAGE=VERSION
```

`plan`은 변경하지 않습니다. `install`도 검증된 계획을 다시 출력하고 **`REPAIR` 입력**을
받은 뒤에만 적용합니다. native architecture의 명시한 대상 밖의 기존 패키지 변경과
다운그레이드·모든 삭제·핵심 OS 변경은
차단하며, 적용 후 전체 의존성을 검사합니다. 버전이 없거나 캐시 전체를 지정하는 이전
일괄 복구 사용법은 지원하지 않습니다. 미완료 dpkg transaction이나 libc/systemd/커널/드라이버
복구는 이 도구의 범위가 아니므로 별도 승인된 복구 절차를 사용합니다.

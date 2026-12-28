# auto-resize-controller

Kubernetes controller, რომელიც გაშვებულ პოდებს CPU/RAM-ს ადგილზე, გადატვირთვის გარეშე უცვლის `pods/resize` subresource-ით. Deployment, ReplicaSet და HPA ხელუხლებელია. VPA და Prometheus საჭირო არ არის.

**სტატუსი: ეტაპი 1 (MVP).** Webhook (ეტაპი 2), eviction და Slack (ეტაპი 3) ჯერ არ არის.

## მოთხოვნები

- Kubernetes 1.33+ (in-place resize). 1.33-ზე RAM limit-ის შემცირებას API უარყოფს: ზრდა მუშაობს, შემცირების ცდა კი ლოგში შეცდომად ჩანს.
- metrics-server.

## წესები

პროცენტი პოდის მიმდინარე request-იდან ითვლება. შეფასება ყოველ 15 წამში ხდება.

| პირობა | მოქმედება |
|---|---|
| CPU > 80%, HPA max-ზე დაბლაა | არაფერი |
| CPU > 80% 30 წამი, HPA max-ზეა ან CPU-ს HPA არ არის | request = საშუალო მოხმარება / 0.8, workload-ის ყველა პოდზე |
| RAM > 80% | მხოლოდ ამ პოდს, დაუყოვნებლად: მოხმარება / 0.8, მაგრამ მინიმუმ +25% |
| < 40% 30 წუთი | −20%, შემდეგ ახალი 30 წუთი. მანიფესტზე დაბლა არასდროს |
| მეტრიკა არ არის ან 2 წუთზე ძველია | არაფერი, ტაიმერი თავიდან იწყება |

- Limit request-თან ერთად იზრდება მანიფესტის პროპორციით, `maxPerPod`-მდე. თუ მანიფესტის limit უკვე მეტია, არ მცირდება.
- QoS კლასი არ იცვლება: Burstable პოდის request limit-ს ბოლომდე ვერ უტოლდება.
- 30 წამი და 30 წუთი მეტრიკის ნიმუშების დროით ითვლება, ერთი ნიმუშის ორჯერ წაკითხვა მტკიცებულება არ არის. metrics-server-ის `--metric-resolution=60s`-ზე CPU-ს რეაქცია დაახლოებით 60 წამია, 15s-ზე 30.
- ტაიმერები მეხსიერებაშია. Restart ან leader-ის ცვლა მათ თავიდან იწყებს.

## რა არ იმართება

ლოგში მიზეზი ერთხელ იწერება:

- `NoManifestRequest`: კონტეინერს მანიფესტში request (და limit) არ აქვს. აქვე შედის webhook-ით ჩასმული sidecar-ები და LimitRange-ით მიღებული მნიშვნელობები.
- `ResizeWouldRestart`: `resizePolicy: RestartContainer`.
- `ResizePending`: ნოდზე ადგილი არ არის. პოდი აღარ იზრდება, სანამ წინა resize არ შესრულდება.
- `AtCap`: `maxPerPod` ან `maxGrowthFactor` ამოიწურა.

ასევე გამოტოვებულია `kube-system` (ყოველთვის), pod-level resources-ის მქონე პოდები, StatefulSet და DaemonSet.

Workload-ის გამორთვა: Deployment-ზე annotation `autoscale.example.io/enabled: "false"`. უკან ჩასართავად მნიშვნელობა `"true"`-ზე შეცვალეთ. წაშლა საკმარისი არ არის, რადგან Deployment controller ReplicaSet-იდან annotation-ს არ შლის.

## გაშვება

ჯერ მხოლოდ test კლასტერზე:

```bash
make docker-build docker-push IMG=<registry>/auto-resize-controller:<tag>
```

```bash
make deploy IMG=<registry>/auto-resize-controller:<tag>
```

```bash
kubectl apply -f config/samples/autoscale_v1_clusterautoresize.yaml
```

ნაგულისხმევი რეჟიმი `DryRun`-ია და მხოლოდ ლოგავს. ნამდვილი resize: `spec.mode: Resize`.

```bash
kubectl logs -n auto-resize-controller-system -l control-plane=controller-manager -f
```

## დეველოპმენტი

- `internal/decision`: წესები, სუფთა პაკეტი Kubernetes client-ის გარეშე.
- `internal/controller`: კლასტერის წაკითხვა და patch.
- `make test`: unit + envtest. `make test-e2e`: kind + metrics-server.

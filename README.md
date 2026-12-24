# Agent của Vitastor Backup

Agent backup các thư mục bạn chọn trên một máy Linux về console Vitastor Backup trong mạng nội bộ. Bạn quyết định console được backup thư mục nào trên máy đó.

Agent chạy bằng tài khoản `vitastor-backup-agent`, không chạy bằng root. Tài khoản này chỉ backup được file mà nó có quyền đọc.

## Cài đặt

Gói `.deb` dành cho máy amd64 dùng systemd, đã thử trên Ubuntu 24.04.

1. Tải file `.deb` và `SHA256SUMS` trong mục [Releases](https://github.com/PHAMXUANKHIEM/vitastor-backup-agent/releases), rồi chép sang máy cần backup.
2. Kiểm tra file và cài:

   ```sh
   sha256sum -c SHA256SUMS
   sudo apt install ./vitastor-backup-agent_0.1.0_amd64.deb
   ```

## Ghi danh máy

1. Nhờ Admin mở trang **Máy** trên console, chọn **Thêm máy** và gửi cho bạn mã ghi danh, địa chỉ agent và SHA-256 của CA. Mã dùng một lần và hết hạn sau 30 phút.
2. Cấp cho tài khoản `vitastor-backup-agent` quyền đọc các thư mục cần backup. Ví dụ với `/srv/app`:

   ```sh
   sudo setfacl -R -m u:vitastor-backup-agent:rX -m d:u:vitastor-backup-agent:rX /srv/app
   ```

   Tài khoản này cũng cần quyền đi qua các thư mục cha. Lệnh `setfacl` nằm trong gói `acl`.
3. Ghi danh, rồi dán mã khi được hỏi. Mỗi `--root` là một thư mục mà console được phép backup:

   ```sh
   sudo vitastor-backup-agent enroll --server '<địa chỉ agent>' \
     --ca-sha256 '<SHA-256 của CA>' --root /srv/app --root /etc/app
   ```
4. Chạy agent và xem trạng thái:

   ```sh
   sudo systemctl enable --now vitastor-backup-agent.service
   sudo vitastor-backup-agent status
   ```
5. Nhờ Admin gán **Policy** cho máy. Policy đặt thư mục, lịch chạy và số bản giữ lại. Để thử ngay, Admin chọn **Backup ngay** trong trang **Máy**.

## Lấy lại file

Admin mở **Máy**, chọn **Lịch sử**, rồi **Duyệt file** ở bản backup cần dùng. Nút **Tải xuống** tải từng file. Bản này chưa tải được cả thư mục trong một lần và chưa tự ghi file về máy.

## Vận hành

- Xem log: `journalctl -u vitastor-backup-agent.service`.
- Danh sách thư mục được phép nằm trong `/etc/vitastor-backup-agent/agent.json`. Sau khi sửa, chạy `sudo systemctl restart vitastor-backup-agent.service`.
- Khoá riêng của máy nằm trong `/var/lib/vitastor-backup-agent/identity.json`. Không chép file này sang máy khác.
- Để ghi danh lại, nhờ Admin chọn **Thu hồi** trong trang **Máy** và cấp mã mới.

## Gỡ agent

1. Nhờ Admin chọn **Thu hồi** trong trang **Máy**.
2. Chạy `sudo apt remove vitastor-backup-agent`. Gói giữ lại cấu hình và khoá để dùng khi cài lại.
3. Nếu không dùng lại máy này, xoá `/etc/vitastor-backup-agent` và `/var/lib/vitastor-backup-agent`.

## Build từ mã nguồn

Cần Go 1.27 trở lên và `make`.

```sh
make test
make deb VERSION=0.1.0
```

File `.deb` nằm trong `build/`. Trên máy có `rpmbuild`, lệnh `make rpm VERSION=0.1.0` tạo gói RPM. Gói RPM chưa được cài thử.

Giao thức giữa agent và console: [spec/agent-v1.md](spec/agent-v1.md).

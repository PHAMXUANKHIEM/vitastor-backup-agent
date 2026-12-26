Name: vitastor-backup-agent
Version: %{agent_version}
Release: 1%{?dist}
Summary: Vitastor Backup folder agent
License: LicenseRef-Proprietary
Source0: vitastor-backup-agent
Source1: vitastor-backup-agent.service
Source2: sysusers.conf
Source3: tmpfiles.conf
Source4: vitastor-backup-agent.desktop
Source5: logo.svg
Requires(post): systemd
Requires(preun): systemd
%global debug_package %{nil}

%description
Backs up allowed Linux directories to a Vitastor Backup console.

%install
install -Dm0755 %{SOURCE0} %{buildroot}%{_bindir}/%{name}
ln -s %{name} %{buildroot}%{_bindir}/vita-agent
install -Dm0644 %{SOURCE1} %{buildroot}%{_prefix}/lib/systemd/system/%{name}.service
install -Dm0644 %{SOURCE2} %{buildroot}%{_prefix}/lib/sysusers.d/%{name}.conf
install -Dm0644 %{SOURCE3} %{buildroot}%{_prefix}/lib/tmpfiles.d/%{name}.conf
install -Dm0644 %{SOURCE4} %{buildroot}%{_datadir}/applications/%{name}.desktop
install -Dm0644 %{SOURCE5} %{buildroot}%{_datadir}/icons/hicolor/scalable/apps/%{name}.svg

%post
systemd-sysusers %{name}.conf
systemd-tmpfiles --create %{name}.conf
if [ -d /run/systemd/system ]; then
    systemctl daemon-reload
    systemctl try-restart %{name}.service
fi

%preun
if [ "$1" -eq 0 ] && [ -d /run/systemd/system ]; then
    systemctl disable --now %{name}.service
fi

%files
%{_bindir}/%{name}
%{_bindir}/vita-agent
%{_prefix}/lib/systemd/system/%{name}.service
%{_prefix}/lib/sysusers.d/%{name}.conf
%{_prefix}/lib/tmpfiles.d/%{name}.conf
%{_datadir}/applications/%{name}.desktop
%{_datadir}/icons/hicolor/scalable/apps/%{name}.svg

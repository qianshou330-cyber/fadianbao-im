import 'dart:async';
import 'dart:convert';

import 'package:cryptography/cryptography.dart';
import 'package:flutter/foundation.dart';
import 'package:http/http.dart' as http;

import '../../brand/brand_config.dart';
import '../../features/updater/update_service.dart';
import '../models/models.dart';

enum RouteHealthState {
  healthy('已连接'),
  reconnecting('正在重连...'),
  switchingRoute('正在自动切换至备用线路...'),
  offline('等待网络恢复...');

  final String label;
  const RouteHealthState(this.label);
}

class VerifiedRouteManifest {
  final String clusterId;
  final int revision;
  final DateTime? expiresAt;
  final List<RouteEndpoint> endpoints;
  final List<String> beaconUrls;
  final List<String> dohTxtHosts;

  const VerifiedRouteManifest({
    required this.clusterId,
    required this.revision,
    this.expiresAt,
    required this.endpoints,
    this.beaconUrls = const [],
    this.dohTxtHosts = const [],
  });
}

/// Self-healing Anti-DDoS & Anti-Block dynamic endpoint router:
/// 1. Verifies Ed25519 signed route manifests (`payload_b64` + `signature_b64`),
///    rejecting tampered payloads, wrong keys, expired manifests, and revision rollbacks.
/// 2. Discovers updated routes concurrently from multiple independent beacons:
///    - Public GitHub Release (with optional domestic acceleration mirror)
///    - Custom backup JSON beacons (R2 / OSS / COS)
///    - DNS-over-HTTPS (DoH) TXT records (Cloudflare 1.1.1.1 & AliDNS 223.5.5.5)
///    - Active server `/api/v1/cluster/routes`
/// 3. Performs Happy Eyeballs concurrent `/api/v1/health` racing (3s timeout) with
///    exponential cooldown backoff for unhealthy edges.
class EndpointRouter extends ChangeNotifier {
  final List<RouteEndpoint> _endpoints = [];
  final List<String> _beaconUrls = [];
  final List<String> _dohTxtHosts = [];
  final Map<String, DateTime> _cooldownUntil = {};
  final Map<String, int> _failStreaks = {};

  String _publicKeyB64;
  String _mirrorPrefix;
  String _clusterId;
  int _cachedRevision = 0;
  int _activeIndex = 0;
  RouteHealthState _healthState = RouteHealthState.healthy;
  String _statusDetail = '';
  DateTime? _lastBeaconSync;

  final http.Client? _injectedClient;

  EndpointRouter({
    List<RouteEndpoint>? initialEndpoints,
    List<String>? beaconUrls,
    List<String>? dohTxtHosts,
    String publicKeyB64 = BrandConfig.routePublicKeyB64,
    String mirrorPrefix = '',
    String clusterId = '',
    http.Client? client,
  })  : _publicKeyB64 = publicKeyB64,
        _mirrorPrefix = mirrorPrefix,
        _clusterId = clusterId,
        _injectedClient = client {
    if (initialEndpoints != null && initialEndpoints.isNotEmpty) {
      _endpoints.addAll(initialEndpoints);
    }
    if (beaconUrls != null) {
      _beaconUrls.addAll(beaconUrls);
    }
    if (dohTxtHosts != null) {
      _dohTxtHosts.addAll(dohTxtHosts);
    }
  }

  List<RouteEndpoint> get endpoints => List.unmodifiable(_endpoints);
  List<String> get beaconUrls => List.unmodifiable(_beaconUrls);
  List<String> get dohTxtHosts => List.unmodifiable(_dohTxtHosts);
  String get publicKeyB64 => _publicKeyB64;
  String get clusterId => _clusterId;
  int get cachedRevision => _cachedRevision;
  RouteHealthState get healthState => _healthState;
  String get statusDetail => _statusDetail;
  DateTime? get lastBeaconSync => _lastBeaconSync;

  RouteEndpoint? get activeEndpoint {
    if (_endpoints.isEmpty) return null;
    if (_activeIndex < 0 || _activeIndex >= _endpoints.length) {
      _activeIndex = 0;
    }
    return _endpoints[_activeIndex];
  }

  void configure({
    List<RouteEndpoint>? endpoints,
    List<String>? beaconUrls,
    List<String>? dohTxtHosts,
    String? publicKeyB64,
    String? mirrorPrefix,
    String? clusterId,
  }) {
    if (endpoints != null) {
      _endpoints
        ..clear()
        ..addAll(endpoints);
      _endpoints.sort((a, b) => a.priority.compareTo(b.priority));
      _activeIndex = 0;
    }
    if (beaconUrls != null) {
      _beaconUrls
        ..clear()
        ..addAll(beaconUrls);
    }
    if (dohTxtHosts != null) {
      _dohTxtHosts
        ..clear()
        ..addAll(dohTxtHosts);
    }
    if (publicKeyB64 != null) _publicKeyB64 = publicKeyB64;
    if (mirrorPrefix != null) _mirrorPrefix = mirrorPrefix;
    if (clusterId != null && clusterId.isNotEmpty) _clusterId = clusterId;
    notifyListeners();
  }

  void setHealthState(RouteHealthState state, [String detail = '']) {
    if (_healthState == state && _statusDetail == detail) return;
    _healthState = state;
    _statusDetail = detail;
    notifyListeners();
  }

  void selectEndpointById(String id) {
    final idx = _endpoints.indexWhere((e) => e.id == id);
    if (idx >= 0) {
      _activeIndex = idx;
      _healthState = RouteHealthState.healthy;
      _statusDetail = '已手动切换至 ${_endpoints[idx].name}';
      notifyListeners();
    }
  }

  /// Signs a payload in Dart (primarily for tests & diagnostics) using Ed25519.
  static Future<Map<String, dynamic>> signManifestForTest({
    required Map<String, dynamic> payload,
    required SimpleKeyPair keyPair,
  }) async {
    final rawBytes = utf8.encode(jsonEncode(payload));
    final algo = Ed25519();
    final sig = await algo.sign(rawBytes, keyPair: keyPair);
    return {
      'payload': payload,
      'payload_b64': base64Encode(rawBytes),
      'signature_b64': base64Encode(sig.bytes),
    };
  }

  /// Verifies an Ed25519-signed route manifest generated by Go `route-signer`
  /// or [signManifestForTest]. Returns null if signature, key, expiry, or
  /// anti-rollback revision check fails!
  static Future<VerifiedRouteManifest?> verifySignedManifest(
    Map<String, dynamic> jsonMap, {
    required String publicKeyB64,
    int minRevision = 0,
    DateTime? now,
  }) async {
    final cleanPub = publicKeyB64.trim();
    if (cleanPub.isEmpty) return null;
    final payloadB64 = (jsonMap['payload_b64'] as String?) ?? '';
    final sigB64 = (jsonMap['signature_b64'] as String?) ?? '';
    if (payloadB64.isEmpty || sigB64.isEmpty) return null;

    try {
      final pubBytes = base64Decode(cleanPub);
      final rawBytes = base64Decode(payloadB64);
      final sigBytes = base64Decode(sigB64);
      if (pubBytes.length != 32 || sigBytes.length != 64) return null;

      final algo = Ed25519();
      final pubKey = SimplePublicKey(pubBytes, type: KeyPairType.ed25519);
      final valid = await algo.verify(
        rawBytes,
        signature: Signature(sigBytes, publicKey: pubKey),
      );
      if (!valid) return null;

      final decoded =
          jsonDecode(utf8.decode(rawBytes)) as Map<String, dynamic>;
      final revision = (decoded['revision'] as int?) ?? 0;
      if (revision < minRevision) return null;

      final expStr = (decoded['expires_at'] as String?) ?? '';
      DateTime? expiresAt;
      if (expStr.isNotEmpty) {
        expiresAt = DateTime.tryParse(expStr);
        if (expiresAt != null &&
            (now ?? DateTime.now().toUtc()).isAfter(expiresAt.toUtc())) {
          return null;
        }
      }

      final rawEps = (decoded['endpoints'] as List?) ?? const [];
      final endpoints = rawEps
          .whereType<Map<String, dynamic>>()
          .map(RouteEndpoint.fromJson)
          .where((e) => e.apiUrl.isNotEmpty)
          .toList()
        ..sort((a, b) => a.priority.compareTo(b.priority));
      if (endpoints.isEmpty) return null;

      return VerifiedRouteManifest(
        clusterId: (decoded['cluster_id'] as String?) ?? '',
        revision: revision,
        expiresAt: expiresAt,
        endpoints: endpoints,
        beaconUrls: ((decoded['beacon_urls'] as List?) ?? const [])
            .map((e) => e.toString())
            .where((e) => e.isNotEmpty)
            .toList(),
        dohTxtHosts: ((decoded['doh_txt_hosts'] as List?) ?? const [])
            .map((e) => e.toString())
            .where((e) => e.isNotEmpty)
            .toList(),
      );
    } catch (_) {
      return null;
    }
  }

  /// Parses DNS-over-HTTPS (Cloudflare / AliDNS) JSON TXT answer payloads.
  /// Supports `fdb1:<base64_signed_manifest_json>` or `fdb-url:<https://...>`.
  static List<String> extractTxtValuesFromDohJson(Map<String, dynamic> doh) {
    final answers = (doh['Answer'] as List?) ?? const [];
    final out = <String>[];
    for (final a in answers) {
      if (a is! Map) continue;
      final type = a['type'];
      if (type != null && type != 16) continue;
      var data = (a['data'] as String?) ?? '';
      // Strip surrounding/concatenated TXT quotes
      data = data.replaceAll('"', '').trim();
      if (data.isNotEmpty) out.add(data);
    }
    return out;
  }

  /// Happy Eyeballs concurrent `/api/v1/health` probe across all configured
  /// endpoints. Updates per-endpoint latency & healthy flags and picks fastest.
  Future<RouteEndpoint?> probeAndSelectBest({
    Duration timeout = const Duration(seconds: 3),
    bool ignoreCooldown = false,
  }) async {
    if (_endpoints.isEmpty) return null;
    final owns = _injectedClient == null;
    final client = _injectedClient ?? http.Client();
    final now = DateTime.now();

    try {
      final results = await Future.wait(
        List.generate(_endpoints.length, (i) async {
          final ep = _endpoints[i];
          final cool = _cooldownUntil[ep.id];
          if (!ignoreCooldown && cool != null && now.isBefore(cool)) {
            return (i, false, -1, '');
          }
          final sw = Stopwatch()..start();
          try {
            final base = ep.apiUrl.replaceAll(RegExp(r'/+$'), '');
            final resp = await client
                .get(Uri.parse('$base/api/v1/health'))
                .timeout(timeout);
            sw.stop();
            if (resp.statusCode >= 200 && resp.statusCode < 300) {
              var cid = '';
              try {
                final body = jsonDecode(utf8.decode(resp.bodyBytes))
                    as Map<String, dynamic>;
                cid = (body['cluster_id'] as String?) ?? '';
              } catch (_) {}
              return (i, true, sw.elapsedMilliseconds, cid);
            }
          } catch (_) {
            sw.stop();
          }
          return (i, false, -1, '');
        }),
      );

      int? bestIdx;
      int bestScore = 1 << 30;
      for (final (idx, ok, rtt, cid) in results) {
        final ep = _endpoints[idx];
        _endpoints[idx] = ep.copyWith(
          healthy: ok,
          lastLatencyMs: ok ? rtt : -1,
        );
        if (ok) {
          _failStreaks.remove(ep.id);
          _cooldownUntil.remove(ep.id);
          if (cid.isNotEmpty && _clusterId.isEmpty) {
            _clusterId = cid;
          }
          final score = ep.priority * 10 + rtt;
          if (score < bestScore) {
            bestScore = score;
            bestIdx = idx;
          }
        }
      }

      if (bestIdx != null) {
        _activeIndex = bestIdx;
        _healthState = RouteHealthState.healthy;
        _statusDetail =
            '${_endpoints[bestIdx].name} (${_endpoints[bestIdx].lastLatencyMs}ms)';
        notifyListeners();
        return _endpoints[bestIdx];
      }
      _healthState = RouteHealthState.offline;
      _statusDetail = '当前缓存线路均不可达';
      notifyListeners();
      return null;
    } finally {
      if (owns) client.close();
    }
  }

  /// Reports active endpoint failure, applies exponential backoff cooldown,
  /// fails over to next healthy backup, and falls back to multi-beacon discovery
  /// when all cached endpoints fail.
  Future<RouteEndpoint?> reportFailureAndSwitch({
    String? failedEndpointId,
  }) async {
    final targetId = failedEndpointId ?? activeEndpoint?.id;
    if (targetId != null) {
      final streak = (_failStreaks[targetId] ?? 0) + 1;
      _failStreaks[targetId] = streak;
      final coolSec = streak == 1 ? 15 : (streak == 2 ? 60 : 300);
      _cooldownUntil[targetId] =
          DateTime.now().add(Duration(seconds: coolSec));
      final idx = _endpoints.indexWhere((e) => e.id == targetId);
      if (idx >= 0) {
        _endpoints[idx] = _endpoints[idx].copyWith(healthy: false);
      }
    }

    setHealthState(RouteHealthState.switchingRoute, '正在自动切换至备用线路...');

    // 1. Race remaining cached endpoints first
    final nextLocal = await probeAndSelectBest();
    if (nextLocal != null) {
      return nextLocal;
    }

    // 2. All cached edges failed -> fetch fresh Ed25519-signed routes from beacons!
    final synced = await refreshFromBeacons();
    if (synced) {
      final afterSync = await probeAndSelectBest(ignoreCooldown: true);
      if (afterSync != null) return afterSync;
    }

    setHealthState(RouteHealthState.offline, '所有线路暂时不可达，将在后台持续重试');
    return null;
  }

  /// Queries all configured beacons (GitHub + mirror + custom JSON + DoH TXT)
  /// and atomically adopts the highest-revision Ed25519-verified route table.
  Future<bool> refreshFromBeacons() async {
    if (_publicKeyB64.trim().isEmpty) return false;
    final owns = _injectedClient == null;
    final client = _injectedClient ?? http.Client();

    try {
      final candidateUrls = <String>{
        ..._beaconUrls.map((u) => UpdateService.applyMirror(u, _mirrorPrefix)),
        ..._beaconUrls,
      }.toList();

      // Resolve any DoH TXT beacons concurrently (Cloudflare + AliDNS)
      final inlineManifests = <Map<String, dynamic>>[];
      for (final host in _dohTxtHosts) {
        final dohUrls = [
          'https://cloudflare-dns.com/dns-query?name=$host&type=TXT',
          'https://dns.alidns.com/resolve?name=$host&type=16',
        ];
        for (final dohUrl in dohUrls) {
          try {
            final resp = await client.get(
              Uri.parse(dohUrl),
              headers: const {'Accept': 'application/dns-json'},
            ).timeout(const Duration(seconds: 4));
            if (resp.statusCode == 200) {
              final dohMap = jsonDecode(utf8.decode(resp.bodyBytes))
                  as Map<String, dynamic>;
              for (final txt in extractTxtValuesFromDohJson(dohMap)) {
                if (txt.startsWith('fdb1:')) {
                  final raw = utf8.decode(base64Decode(txt.substring(5)));
                  inlineManifests
                      .add(jsonDecode(raw) as Map<String, dynamic>);
                } else if (txt.startsWith('fdb-url:')) {
                  candidateUrls.add(txt.substring(8).trim());
                }
              }
              break;
            }
          } catch (_) {}
        }
      }

      VerifiedRouteManifest? best;
      for (final m in inlineManifests) {
        final v = await verifySignedManifest(
          m,
          publicKeyB64: _publicKeyB64,
          minRevision: _cachedRevision,
        );
        if (v != null && (best == null || v.revision > best.revision)) {
          best = v;
        }
      }

      for (final url in candidateUrls) {
        try {
          final resp = await client
              .get(Uri.parse(url))
              .timeout(const Duration(seconds: 5));
          if (resp.statusCode == 200) {
            final m = jsonDecode(utf8.decode(resp.bodyBytes))
                as Map<String, dynamic>;
            final v = await verifySignedManifest(
              m,
              publicKeyB64: _publicKeyB64,
              minRevision: _cachedRevision,
            );
            if (v != null && (best == null || v.revision > best.revision)) {
              best = v;
            }
          }
        } catch (_) {}
      }

      if (best != null) {
        _cachedRevision = best.revision;
        if (best.clusterId.isNotEmpty) _clusterId = best.clusterId;
        _endpoints
          ..clear()
          ..addAll(best.endpoints);
        _cooldownUntil.clear();
        _failStreaks.clear();
        _activeIndex = 0;
        if (best.beaconUrls.isNotEmpty) {
          for (final b in best.beaconUrls) {
            if (!_beaconUrls.contains(b)) _beaconUrls.add(b);
          }
        }
        if (best.dohTxtHosts.isNotEmpty) {
          for (final h in best.dohTxtHosts) {
            if (!_dohTxtHosts.contains(h)) _dohTxtHosts.add(h);
          }
        }
        _lastBeaconSync = DateTime.now();
        notifyListeners();
        return true;
      }
      return false;
    } finally {
      if (owns) client.close();
    }
  }
}

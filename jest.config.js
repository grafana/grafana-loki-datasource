// force timezone to UTC to allow tests to work regardless of local timezone
process.env.TZ = 'UTC';

const baseConfig = require('./.config/jest.config');

module.exports = {
  ...baseConfig,
  transform: {
    ...baseConfig.transform,
    // Allowlisted dependencies such as D3 now ship .mjs entry points.
    '^.+\\.mjs$': baseConfig.transform['^.+\\.(t|j)sx?$'],
  },
  moduleNameMapper: {
    ...require('./.config/jest.config').moduleNameMapper,
    '^monaco-editor$': '<rootDir>/src/__mocks__/monaco-editor.ts',
  },
  transformIgnorePatterns: [
    require('./.config/jest/utils').nodeModulesToTransform([
      ...require('./.config/jest/utils').grafanaESModules,
      'monaco-editor',
      '@openfeature/ofrep-web-provider',
      '@openfeature/web-sdk',
      '@lezer/lr',
      '@lezer/common',
      '@lezer/highlight',
      '@grafana/lezer-logql',
      '@marcbachmann/cel-js',
      '@react-hookz/web',
      '@ver0/deep-equal',
    ]),
  ],
};
